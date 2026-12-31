"""Exercise a trusted Standard ZIP over S18 with only disposable -Stand profiles.

Set TOOLKIT_TEST_KIT to the candidate ZIP and TOOLKIT_TEST_KIT_SHA256 to
its expected hash. The GUI and final interactive action are never started.
"""
from contextlib import closing
from hashlib import sha256
import io
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from zipfile import ZipFile

HERE = Path(__file__).resolve().parents[1]
ROOT = HERE.parents[2]
sys.path.insert(0, str(HERE))
import build_agent_setup as builder

PS = Path(os.environ.get('SystemRoot', '')) / 'System32/WindowsPowerShell/v1.0/powershell.exe'
S18 = '26.D28.S18-d669357e98eef4b5'
BASE = ROOT / 'build' / f'Toolkit-RDP-{S18}-win-x64.zip'
BASE_HASH = 'db39976fd65c7084ce1c05a8dabb1f58c7f50d35d6d0e0eb87f7bd5c61da9be5'
KIT = os.environ.get('TOOLKIT_TEST_KIT')
EXPECTED = os.environ.get('TOOLKIT_TEST_KIT_SHA256')


def digest(data):
    return sha256(data).hexdigest()


@unittest.skipUnless(os.name == 'nt' and KIT and EXPECTED, 'opt in with a trusted Windows ZIP and SHA-256')
class TestAgentPreserve(unittest.TestCase):
    def test_keep_pair(self):
        old = BASE.read_bytes()
        self.assertEqual(digest(old), BASE_HASH)
        release, dev, agent, setup, epf = builder.collect(Path(KIT), EXPECTED)
        self.assertFalse(dev)
        self.assertNotEqual(release, S18)
        self.assertEqual(digest(epf), builder.STANDARD['epf_sha256'])
        archive = Path(KIT).read_bytes()
        self.assertEqual(digest(archive), EXPECTED.lower())
        with ZipFile(io.BytesIO(archive)) as candidate:
            wizard = candidate.read(f'Toolkit-Agent-{release}-Setup.exe')
        # Validate the actual embedded files, including the reviewed service
        # template. Fail before running if the installer diverges.
        service = (HERE/'Service-Agent.ps1').read_text(encoding='utf-8-sig')
        for key, value in {'AGENT': digest(agent), 'SETUP': digest(setup), 'RELEASE': release,
                           'SUFFIX': '', 'PAIR': 'yes', 'UPGRADE': 'yes', 'EPF': digest(epf),
                           'EPF_NAME': builder.BUNDLED_EPF}.items():
            service = service.replace('@@' + key + '@@', value)
        for payload in [agent, setup, epf, service.encode('utf-8-sig')]:
            self.assertEqual(wizard.count(payload), 1, 'unexpected wizard payload')

        # Only a temporary copy is instrumented. Never start an agent window,
        # open a virtual channel, or alter the real startup folder.
        marker = '$process=[Diagnostics.Process]::Start($info)'
        self.assertEqual(service.count(marker), 1)
        service = service.replace(marker, r"""
        if ($Interactive) {
            if (!$Stand -or !$TestProfile -or $Argument -cne '--tray') {throw 'Unexpected launch'}
            [IO.File]::AppendAllText((Join-Path $local 'starts.txt'),$Path+[char]10)
            return
        }
        if ($Argument -cne '-check') {throw 'Unexpected agent action'}
        """ + marker)
        with tempfile.TemporaryDirectory(prefix='keep-', dir=ROOT/'.local') as tmp:
            old_dir, new_dir = Path(tmp)/'old', Path(tmp)/'new'
            old_dir.mkdir()
            new_dir.mkdir()
            with ZipFile(io.BytesIO(old)) as previous:
                for name in 'Setup.ps1', 'toolkit-agent.exe':
                    (old_dir/name).write_bytes(previous.read('Agent/' + name))
            (new_dir/'Service-Agent.ps1').write_bytes(service.encode('utf-8-sig'))
            (new_dir/'Setup.ps1').write_bytes(setup)
            (new_dir/'toolkit-agent.exe').write_bytes(agent)
            (new_dir/builder.BUNDLED_EPF).write_bytes(epf)
            for startup in (True, False):
                with self.subTest(startup=startup):
                    self.check_profile(old_dir, new_dir, release, startup)

    def check_profile(self, old, new, release, startup):
        local = old.parent / ('enabled' if startup else 'disabled')
        links = local/'stand-shortcuts'
        links.mkdir(parents=True)
        link = links/'1C MCP Toolkit Agent-Stand.lnk'
        root = local/'1C-MCP-Toolkit/RDP-Stand/Agent'
        profile = local/'1C-MCP-Toolkit-RDP-Agent'
        env = dict(os.environ, LOCALAPPDATA=str(local), APPDATA=str(local),
                   TEMP=str(local), TMP=str(local), PSModulePath=str(PS.parent/'Modules'))

        def run(*args, code=0):
            result = subprocess.run(args, cwd=local, env=env, capture_output=True, timeout=50,
                                    creationflags=subprocess.CREATE_NO_WINDOW)
            self.assertEqual(result.returncode, code, result.stderr.decode(errors='replace')[:500])
            return result.stdout.decode(errors='replace').splitlines()

        def ps(script, action, *args, code=0):
            run(PS, '-NoProfile', '-NonInteractive', '-File', script, '-Action', action,
                '-Stand', '-TestProfile', local, *args, code=code)

        ps(old/'Setup.ps1', 'Install')
        exe = root/S18/'toolkit-agent.exe'
        old_digest = digest((old/'toolkit-agent.exe').read_bytes())
        self.assertEqual(digest(exe.read_bytes()), old_digest)
        if startup:
            ps(old/'Setup.ps1', 'EnableStartup')
        self.assertEqual(link.exists(), startup)
        shortcut = link.read_bytes() if startup else None
        terminal = run(exe, '-init')
        pc, public = run(exe, '-pc', '-init')
        run(exe, '-trust', public, '-fingerprint', pc.split()[1])
        run(exe, '-pc', '-peer', 'stand', '-trust', terminal[1], '-fingerprint', terminal[0].split()[1])
        policy = profile/'policy.json'
        policy.write_bytes(b'{"access_mode":"observe","allow":[]}')
        peer = profile/'peer-pc.json'
        args = ['-Linked', '-SeenPeer', digest(peer.read_bytes()), '-SeenPolicy', digest(policy.read_bytes())]
        if startup:
            args.append('-Startup')
        db = profile/'operations.db'

        def snapshot():
            return {f: digest(f.read_bytes()) for f in profile.iterdir() if f.is_file()}

        with closing(sqlite3.connect(db)) as conn:
            conn.execute('CREATE TABLE operations (state TEXT)')
            conn.execute("INSERT INTO operations VALUES ('unknown')")
            conn.commit()
        starts = local/'starts.txt'
        script = new/'Service-Agent.ps1'
        pending = snapshot()
        ps(script, 'Install', *args, code=11)
        self.assertEqual(snapshot(), pending)
        self.assertFalse((root/release).exists())
        self.assertFalse(starts.exists())
        self.assertEqual(link.read_bytes() if link.exists() else None, shortcut)
        with closing(sqlite3.connect(db)) as conn:
            conn.execute("UPDATE operations SET state='succeeded'")
            conn.commit()
        before = snapshot()
        self.assertEqual(before[peer], pending[peer])
        self.assertEqual(before[policy], pending[policy])
        installed = root/release/'toolkit-agent.exe'
        for attempt, action in enumerate(('Install', 'Repair'), 1):
            ps(script, action, *args)
            self.assertEqual(starts.read_text(encoding='utf-8').splitlines(), [str(installed)] * attempt)
            self.assertEqual(link.exists(), startup)
            self.assertEqual(digest(installed.read_bytes()), digest((new/'toolkit-agent.exe').read_bytes()))
            self.assertEqual(digest((installed.parent/builder.BUNDLED_EPF).read_bytes()), builder.STANDARD['epf_sha256'])
            self.assertEqual(run(installed, '-public'), terminal)
            self.assertEqual(run(installed, '-check'), ['ok'])
            self.assertEqual(snapshot(), before)
            self.assertEqual(digest(exe.read_bytes()), old_digest)


if __name__ == '__main__':
    unittest.main()
