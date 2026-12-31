"""Use an isolated Setup -Stand profile. The test double never opens a live RDP channel."""
from hashlib import sha256
from base64 import b64encode
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time
import unittest

HERE = Path(__file__).resolve().parents[1]
ROOT = HERE.parents[2]
sys.path.insert(0, str(HERE))
import build_agent_setup as builder

WINDOWS = Path(os.environ.get('SystemRoot',''))
CSC = WINDOWS / 'Microsoft.NET/Framework64/v4.0.30319/csc.exe'
PS = WINDOWS / 'System32/WindowsPowerShell/v1.0/powershell.exe'
OLD = '26.D28.S18-0000000000000001'
NEW = builder.STANDARD['epf_version'] + '-0000000000000002'
FIXTURE = r"""
using System;
using System.IO;
using System.Threading;
class Fixture {
    static string Hash(byte[] bytes) {
        using (var h=System.Security.Cryptography.SHA256.Create())
            return BitConverter.ToString(h.ComputeHash(bytes)).Replace("-", "").ToLowerInvariant();
    }
    static int Main(string[] args) {
        var local = Environment.GetEnvironmentVariable("LOCALAPPDATA");
        if (!File.Exists(Path.Combine(local, "test.owner"))) return 7;
        var profile = Path.Combine(local, "1C-MCP-Toolkit-RDP-Agent");
        // Optional end-to-end test of the local consent code. All attempts
        // to start a live agent still go to the inert fixture below.
        var cli = Path.Combine(local, "real-cli.exe");
        if (File.Exists(cli) && (args[0]=="-upgrade-pair" || args[0]=="-rollback-pair" || args[0]=="-check")) {
            using (var p=System.Diagnostics.Process.Start(new System.Diagnostics.ProcessStartInfo(cli,String.Join(" ",args)) {
                UseShellExecute=false, CreateNoWindow=true, WorkingDirectory=local
            })) {
                p.WaitForExit();
                return p.ExitCode;
            }
        }
        if (args[0]=="-check") return File.Exists(Path.Combine(local, "pending")) ? 1 : 0;
        if (args[0]=="-upgrade-pair" || args[0]=="-rollback-pair") {
            var policy=Path.Combine(profile,"policy.json");
            var old=Path.Combine(profile,"old.json");
            var peer=Path.Combine(profile,"peer-pc.json");
            var der=Convert.FromBase64String(File.ReadAllLines(Path.Combine(profile,"identity.pem"))[1]);
            if (args.Length!=6 || Hash(File.ReadAllBytes(peer))!=args[1] || args[2]!="-upgrade-policy" ||
                    args[4]!="-upgrade-terminal" || args[5]!=Hash(der)) return 5;
            bool upgrade=args[0]=="-upgrade-pair";
            var source=upgrade?policy:old;
            if ((File.Exists(source)?Hash(File.ReadAllBytes(source)):"absent")!=args[3]) return 5;
            File.AppendAllText(Path.Combine(local, "migrations"), args[0] + "\n");
            if (upgrade) {
                if (File.Exists(Path.Combine(local,"reject"))) return 5;
                if (File.Exists(policy)) File.Copy(policy,old);
                File.WriteAllText(policy,"{\"confirmed_pair_v1\":\"stand\"}");
            } else {
                if (File.Exists(Path.Combine(local,"refuse-rollback"))) return 5;
                File.Delete(policy);
                if (File.Exists(old)) File.Move(old,policy);
            }
            return 0;
        }
        if (args[0]=="-revoke") {
            File.Delete(Path.Combine(profile, "peer-pc.json"));
            File.Delete(Path.Combine(profile, "pending-pair.json"));
            return 0;
        }
        if (File.Exists(Path.Combine(local, "fail"))) return 2;
        if (args[0]!="-pair" && args[0]!="--tray") return 9;
        File.AppendAllText(Path.Combine(local, "starts"), args[0] + "\n");
        Thread.Sleep(1600);
        return 0;
    }
}
"""
PROBE = """
using System;
using System.IO;
using System.Linq;
using System.Windows.Forms;
class Probe {
    // Build the production form in memory. There is no window, consent,
    // service invocation, or access to the user's actual Startup folder.
    static void FirstPage(string root) {
        bool visited = false;
        AgentSetup.ShowWizard(null, root, Path.Combine(root, "stand-shortcuts"), form => {
            visited = true;
            var controls = form.Controls.Cast<Control>().ToList();
            if (controls.Any(c => !(c is Label || c is Button || c is CheckBox) || c.HasChildren))
                throw new Exception("unexpected input on the first page");
            var labels = String.Join(" ", controls.OfType<Label>().Select(c => c.Text));
            if (!labels.Contains("после привязки") && !labels.Contains("После привязки"))
                throw new Exception("no access notice");
            if (!labels.Contains("покажет код") || !labels.Contains("GoProxy") ||
                labels.Contains("парол") || labels.Contains("базу"))
                throw new Exception("unexpected pairing instructions");
            var startup = controls.OfType<CheckBox>().Single(c => c.Text.StartsWith("Запускать агент"));
            var consent = controls.OfType<CheckBox>().Single(c => c.Text.StartsWith("Согласен предоставить"));
            var install = controls.OfType<Button>().Single(c => c.Text == "Установить");
            if (install.Enabled || consent.Checked || !consent.Enabled || !startup.Enabled ||
                startup.Checked || form.CancelButton == null)
                throw new Exception("unexpected first install options");
            startup.Checked = true;
            if (install.Enabled || consent.Checked) throw new Exception("startup granted consent");
            consent.Checked = true;
            if (!install.Enabled) throw new Exception("install still blocked");
            consent.Checked = false;
            if (install.Enabled) throw new Exception("install enabled without consent");
        });
        if (!visited) throw new Exception("missing first page");
    }

    [STAThread]
    static int Main(string[] args) {
        if (args.Length==2 && args[1]=="first-page") {
            FirstPage(args[0]);
            return 0;
        }
        if (args.Length==2) {
            try {
                var profile = Path.Combine(args[0], "1C-MCP-Toolkit-RDP-Agent");
                var snapshot = AgentSetup.InspectPair(profile,true,false);
                if (snapshot == null || AgentSetup.InspectPair(profile,true,true)!=null ||
                    AgentSetup.InspectPair(profile,false,false)!=null) return 11;
                if (args[1]=="confirmed") return snapshot.Confirmed ? 0 : 12;
                if (snapshot.Confirmed || snapshot.Label.Length!=12) return 13;
                AgentSetup.Service(args[0],AgentSetup.Preflight(),"Install",true,true,false,
                                   snapshot,args[1]=="upgrade");
                return 0;
            } catch(Exception e) {
                Console.Error.WriteLine(e.Message);
                return 14;
            }
        }
        if (args.Length==1) {
            AgentSetup.Service(args[0], AgentSetup.Preflight(), "Install", false, false, false);
            return 0;
        }
        AgentSetup.RequireSystem(10,9);
        try { AgentSetup.RequireSystem(6,9); return 1; } catch (InvalidOperationException) {}
        try { AgentSetup.RequireSystem(10,0); return 2; } catch (InvalidOperationException) {}
        try { AgentSetup.RequireSystem(10,12); return 3; } catch (InvalidOperationException) {}
        try { AgentSetup.Verify(new MemoryStream(new byte[]{5,4}),"000"); return 4; } catch (InvalidDataException) {}
        if (AgentSetup.ChooseAction(false,false,false)!=null || AgentSetup.ChooseAction(true,true,false)!=null ||
            AgentSetup.ChooseAction(true,false,true)!="Repair" || AgentSetup.ChooseAction(true,true,true)!="Remove" ||
            AgentSetup.ChooseAction(false,false,true)!="Install") return 5;
        return 0;
    }
}
"""


@unittest.skipUnless(os.name == 'nt' and CSC.exists(), "Windows x64 with .NET Framework compiler")
class TestAgentSetup(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.temp = tempfile.TemporaryDirectory(prefix='wizard-', dir=ROOT/'.local')
        cls.base = Path(cls.temp.name)
        (cls.base/'Fixture.cs').write_text(FIXTURE)
        (cls.base/'Probe.cs').write_text(PROBE, encoding='utf-8-sig')
        subprocess.run([CSC, '/nologo', '/platform:x64', '/out:fixture.exe', 'Fixture.cs'], cwd=cls.base, check=True)
        cls.agent = (cls.base/'fixture.exe').read_bytes()
        cls.epf = b'inert EPF fixture'
        cls.sha = sha256(cls.agent).hexdigest()
        for version in OLD, NEW:
            source = cls.base/version
            source.mkdir()
            (source/'toolkit-agent.exe').write_bytes(cls.agent)
            epf_name = 'Toolkit-S18.epf' if version == OLD else builder.BUNDLED_EPF
            (source/epf_name).write_bytes(cls.epf)
            values = {'SIDE':'Agent', 'RELEASE':version, 'AGENT':cls.sha, 'MANIFEST':'0'*64,
                      'HASHES':"@{'toolkit-agent.exe'='" + cls.sha + "'}", 'ENVIRONMENT':'standard',
                      'SUFFIX':'','PAIR':'yes','UPGRADE':'yes' if version==NEW else 'no',
                      'EPF':sha256(cls.epf).hexdigest(), 'EPF_NAME':epf_name}
            for name in 'Setup.ps1', 'Service-Agent.ps1':
                script = (HERE/name).read_text(encoding='utf-8')
                for k, v in values.items():
                    script = script.replace('@@' + k + '@@', v)
                (source/name).write_text(script, encoding='utf-8-sig')
                key = 'SETUP' if name == 'Setup.ps1' else 'SERVICE'
                values[key] = sha256((source/name).read_bytes()).hexdigest()
        wizard = (HERE/'AgentSetup.cs').read_text(encoding='utf-8')
        for k,v in values.items():
            wizard = wizard.replace('@@' + k + '@@',v)
        (cls.base/'AgentSetup.cs').write_text(wizard, encoding='utf-8-sig')
        inputs = ['toolkit-agent.exe', 'Setup.ps1', 'Service-Agent.ps1', builder.BUNDLED_EPF]
        subprocess.run([CSC, '/nologo', '/platform:x64', '/define:SETUP_STAND', '/out:probe.exe',
                        '/reference:System.Runtime.Serialization.dll','/main:Probe', 'Probe.cs', 'AgentSetup.cs',
                        *['/resource:' + str(Path(NEW)/src) + ',' + src for src in inputs]],
                       cwd=cls.base,check=True)

    @classmethod
    def tearDownClass(cls):
        cls.temp.cleanup()

    def setUp(self):
        self.local = self.base / (self._testMethodName + " профиль")
        self.local.mkdir()
        (self.local/'test.owner').touch()
        startup = self.local/'stand-shortcuts'
        startup.mkdir()
        self.link = startup/'1C MCP Toolkit Agent-Stand.lnk'
        self.root = self.local/'1C-MCP-Toolkit/RDP-Stand/Agent'
        self.profile = self.local/'1C-MCP-Toolkit-RDP-Agent'
        self.peer = self.profile/'peer-pc.json'

    def call(self, version, action, *args, code=0):
        result = subprocess.run([PS, '-NoProfile', '-NonInteractive', '-File', self.base/version/'Service-Agent.ps1',
                                 '-Action', action, '-Stand', '-TestProfile', self.local, *args],
                                env=dict(os.environ, PSModulePath=str(PS.parent/'Modules')),
                                cwd=self.base, timeout=40, capture_output=True)
        self.assertEqual(result.returncode, code, (result.stdout, result.stderr))

    def test_preflight(self):
        subprocess.run([self.base/'probe.exe'], cwd=self.local, check=True)
        bad = self.local/'bad.zip'
        bad.write_bytes(b"damaged")
        with self.assertRaisesRegex(ValueError, 'SHA-256'):
            builder.build(bad, '0'*64, self.local/'output')
        self.assertFalse((self.local/'output').exists())
        self.assertFalse(self.root.exists())

    def test_first_page_without_database(self):
        before = set(self.local.rglob('*'))
        subprocess.run([self.base/'probe.exe', self.local, 'first-page'], cwd=self.local,
                       timeout=20, check=True)
        self.assertEqual(set(self.local.rglob('*')), before)

    def test_embedded_stand(self):
        subprocess.run([self.base/'probe.exe', self.local], cwd=self.base, timeout=45, check=True)
        self.assertEqual((self.root/NEW/'toolkit-agent.exe').read_bytes(), self.agent)
        epf = self.root/NEW/builder.BUNDLED_EPF
        self.assertEqual(epf.read_bytes(), self.epf)
        self.assertEqual((self.local/'starts').read_text(), '-pair\n')
        self.assertFalse(self.link.exists())
        self.assertFalse(list(self.local.glob('Toolkit-Agent-Setup-*')))
        time.sleep(0.5)
        epf.write_bytes(b'foreign')
        self.call(NEW,'Repair',code=11)
        self.assertEqual(epf.read_bytes(),b'foreign')
        self.profile.mkdir()
        pending = self.profile/'pending-pair.json'
        pending.write_text('pending')
        self.call(NEW, 'Remove', code=14)
        self.assertTrue(pending.exists())
        self.call(NEW, 'Remove', '-Pending')
        self.assertFalse(pending.exists())
        self.assertFalse((self.root/NEW/'toolkit-agent.exe').exists())
        self.assertEqual(epf.read_bytes(), b'foreign')

    def test_lifecycle(self):
        self.call(OLD, 'Install', '-Startup')
        self.assertTrue(self.link.exists())
        self.assertEqual((self.local/'starts').read_text(), '-pair\n')
        self.profile.mkdir()
        self.peer.write_text('fake')
        policy = self.profile / 'policy.json'
        old_policy = b'{"access_mode":"observe","allow":[]}'
        policy.write_bytes(old_policy)
        journal = self.profile / 'journal'
        journal.write_text('preserve')
        old = self.link.read_bytes()
        (self.local/'pending').touch()
        self.call(NEW, 'Install', '-Linked', '-Startup', code=11)
        self.assertEqual(self.link.read_bytes(), old)
        (self.local/'pending').unlink()
        (self.local/'fail').touch()
        self.call(NEW, 'Install', '-Linked', '-Startup', code=11)
        self.assertEqual(self.link.read_bytes(), old)
        self.assertFalse((self.root/NEW).exists())
        (self.local/'fail').unlink()
        self.call(NEW, 'Install', '-Linked', '-Startup')
        self.assertNotEqual(self.link.read_bytes(), old)
        self.assertTrue((self.root/OLD/'toolkit-agent.exe').exists())
        self.assertEqual(self.peer.read_text(), 'fake')
        self.assertEqual(policy.read_bytes(), old_policy)
        self.assertEqual((self.local/'starts').read_text(), '-pair\n--tray\n')
        target = self.root/NEW/'toolkit-agent.exe'
        time.sleep(0.5)
        with target.open('rb'):
            self.call(NEW, 'Remove', '-Linked', code=11)
        self.assertTrue(self.link.exists())
        self.assertTrue(self.peer.exists())
        self.link.chmod(0o444)
        try:
            self.call(NEW, 'Remove', '-Linked', code=11)
            self.assertTrue(self.link.exists())
            self.assertTrue(self.peer.exists())
        finally:
            self.link.chmod(0o666)
        target.write_bytes(b'corrupt')
        self.call(NEW,'Repair','-Linked','-Startup')
        self.assertEqual(target.read_bytes(),self.agent)
        foreign = self.root/NEW/'mine.txt'
        foreign.write_text('keep')
        time.sleep(0.5)
        target.unlink()
        self.call(NEW,'Repair','-Linked','-Startup')
        self.assertEqual(target.read_bytes(),self.agent)
        self.assertTrue(self.link.exists())
        time.sleep(0.5)
        self.call(NEW, 'Remove','-Linked')
        self.assertFalse(self.link.exists())
        self.assertFalse(self.peer.exists())
        self.assertFalse(target.exists())
        self.assertEqual(journal.read_text(), 'preserve')
        self.assertEqual(foreign.read_text(), 'keep')
        self.assertEqual(policy.read_bytes(), old_policy)
        before = (self.local/'starts').read_bytes()
        self.call(NEW, 'Repair', '-Startup', code=13)
        self.assertFalse(target.exists())
        self.assertFalse(self.link.exists())
        self.assertFalse(self.peer.exists())
        self.assertEqual(policy.read_bytes(), old_policy)
        self.assertEqual((self.local/'starts').read_bytes(), before)

    def legacy(self, *, policy=True):
        self.profile.mkdir()
        self.peer.write_bytes(b'{"certificate":"Y2VydGlmaWNhdGU="}')
        self.policy = self.profile/'policy.json'
        self.identity = self.profile/'identity.pem'
        self.journal = self.profile/'journal'
        self.journal.write_bytes(b'prior history')
        der = b'public terminal certificate'
        self.identity.write_bytes(b'-----BEGIN CERTIFICATE-----\r\n'+b64encode(der)+
                                  b'\r\n-----END CERTIFICATE-----\r\nprivate data stand-in\n')
        if policy:
            self.policy.write_bytes(b'\xef\xbb\xbf{"access_mode":"observe","allow":[]}')
        return ['-Linked','-Startup','-Upgrade','-SeenPeer',sha256(self.peer.read_bytes()).hexdigest(),
                '-SeenPolicy',sha256(self.policy.read_bytes()).hexdigest() if policy else 'absent',
                '-SeenTerminal',sha256(der).hexdigest()]

    def probe(self, mode):
        subprocess.run([self.base/'probe.exe', self.local, mode], cwd=self.base, timeout=45, check=True)

    def test_confirm_upgrade(self):
        self.legacy()
        previous = self.policy.read_bytes()
        self.call(OLD,'Install','-Linked','-Startup')
        time.sleep(0.5)  # Let the old stand-in exit as the wizard requires.
        self.probe('upgrade')
        self.probe('confirmed')
        self.assertEqual((self.local/'migrations').read_text(), '-upgrade-pair\n')
        self.assertEqual((self.local/'starts').read_text(), '--tray\n--tray\n')
        self.assertEqual((self.profile/'old.json').read_bytes(), previous)
        self.assertEqual(self.journal.read_bytes(), b'prior history')
        self.assertTrue(self.link.exists())
        time.sleep(0.5)

    def test_preserve_legacy(self):
        self.legacy()
        previous = self.policy.read_bytes()
        self.probe('keep')
        self.assertFalse((self.local/'migrations').exists())
        self.assertEqual(self.policy.read_bytes(), previous)
        self.assertEqual((self.local/'starts').read_text(), '--tray\n')
        self.assertTrue(self.link.exists())
        time.sleep(0.5)

    def test_upgrade_with_startup_disabled(self):
        options = self.legacy()
        options.remove('-Startup')
        self.call(OLD,'Install','-Linked')
        time.sleep(0.5)
        self.assertFalse(self.link.exists())
        (self.local/'pending').touch()
        self.call(NEW,'Install',*options,code=11)
        self.assertFalse((self.local/'migrations').exists())
        self.assertFalse(self.link.exists())
        (self.local/'pending').unlink()
        self.call(NEW,'Install',*options)
        self.assertEqual((self.local/'migrations').read_text(),'-upgrade-pair\n')
        self.assertFalse(self.link.exists())
        self.assertEqual(self.journal.read_bytes(),b'prior history')
        time.sleep(0.5)

    def test_refuse_changed_or_missing_peer(self):
        options = self.legacy()
        self.call(OLD,'Install',*options,code=14)
        self.call(NEW,'Install','-Linked','-Upgrade',code=14)
        self.call(NEW,'Remove',*options,code=14)
        self.call(NEW,'Install',*options,'-Pending',code=14)
        for target in self.peer, self.policy:
            saved = target.read_bytes()
            target.write_bytes(saved + b' ')
            self.call(NEW,'Install',*options,code=14)
            target.unlink()
            self.call(NEW,'Install',*options,code=14)
            target.write_bytes(saved)
        self.call(NEW,'Install',*options[:-1],'0'*64,code=15)
        self.assertFalse(self.link.exists())
        self.assertFalse((self.root/NEW).exists())
        self.assertFalse((self.local/'starts').exists())
        self.assertFalse((self.local/'migrations').exists())

    def test_upgrade_reject_and_rollback(self):
        options = self.legacy()
        prior = self.policy.read_bytes()
        self.call(OLD,'Install','-Linked','-Startup')
        time.sleep(0.5)
        shortcut = self.link.read_bytes()
        (self.local/'reject').touch()
        self.call(NEW,'Install',*options,code=15)
        self.assertEqual(self.policy.read_bytes(), prior)
        self.assertEqual(self.link.read_bytes(), shortcut)
        (self.local/'reject').unlink()
        (self.local/'fail').touch()
        self.call(NEW,'Install',*options,code=11)
        self.assertEqual(self.policy.read_bytes(),prior)
        self.assertEqual(self.link.read_bytes(),shortcut)
        self.assertEqual(self.journal.read_bytes(),b'prior history')
        self.assertFalse((self.root/NEW).exists())
        self.assertEqual((self.local/'migrations').read_text(), '-upgrade-pair\n-upgrade-pair\n-rollback-pair\n')
        (self.local/'refuse-rollback').touch()
        self.call(NEW,'Install',*options,code=16)
        self.assertNotEqual(self.policy.read_bytes(),prior)
        self.assertEqual(self.link.read_bytes(),shortcut)

    def test_missing_legacy_policy(self):
        options = self.legacy(policy=False)
        (self.local/'fail').touch()
        self.call(NEW,'Install',*options,code=11)
        self.assertFalse(self.policy.exists())
        self.assertFalse(self.link.exists())
        (self.local/'fail').unlink()
        self.probe('upgrade')
        self.probe('confirmed')
        time.sleep(0.5)

    @unittest.skipUnless(os.environ.get('TOOLKIT_TEST_UPGRADE_CLI') == '1', 'opt in to building the local agent CLI')
    def test_wizard_go_consent(self):
        # No live installation or real agent starts. Go creates disposable
        # credentials strictly in the test profile.
        env = dict(os.environ, LOCALAPPDATA=str(self.local), APPDATA=str(self.local))
        exe = self.local/'real-cli.exe'
        subprocess.run(['go','build','-trimpath','-o',exe,'./cmd/toolkit-agent'],
                       cwd=ROOT/'go-proxy', env=env, timeout=180, check=True)
        self.assertIn(b'rdp-upgrade-v1', exe.read_bytes())
        def cli(*args):
            result = subprocess.run([exe, *args], cwd=self.local, env=env, capture_output=True,
                                    timeout=20, creationflags=subprocess.CREATE_NO_WINDOW)
            self.assertEqual(result.returncode,0)
            return result.stdout.decode().splitlines()
        terminal, _ = cli('-init')
        pc, public = cli('-pc','-init')
        cli('-trust',public,'-fingerprint',pc.split()[1])
        peer = self.peer.read_bytes()
        policy = self.profile/'policy.json'
        original = b'{"access_mode":"observe","allow":[]}'
        policy.write_bytes(original)
        journal = self.profile/'test-journal.txt'
        journal.write_bytes(b'preserve history')
        options = ['-Linked','-Startup','-Upgrade','-SeenPeer',sha256(peer).hexdigest(),
                   '-SeenPolicy',sha256(original).hexdigest(),'-SeenTerminal',terminal.split()[1]]
        (self.local/'fail').touch()
        self.call(NEW,'Install',*options,code=11)
        self.assertEqual(policy.read_bytes(),original)
        self.assertFalse(self.link.exists())
        (self.local/'fail').unlink()
        self.probe('upgrade')
        self.probe('confirmed')
        self.assertTrue(self.link.exists())
        self.assertEqual(self.peer.read_bytes(),peer)
        self.assertEqual(journal.read_bytes(),b'preserve history')
        self.assertEqual((self.local/'starts').read_text(),'--tray\n')
        time.sleep(0.5)

    def test_conflicts(self):
        from ctypes import windll, wintypes
        create = windll.kernel32.CreateMutexW
        create.argtypes = [wintypes.LPVOID, wintypes.BOOL, wintypes.LPCWSTR]
        create.restype = wintypes.HANDLE
        guard = create(None, False, r"Local\1C.MCP.Toolkit.RDPSessionAgent-Stand")
        self.assertTrue(guard)
        try:
            self.call(OLD, 'Install', code=10)
        finally:
            windll.kernel32.CloseHandle(wintypes.HANDLE(guard))
        self.assertFalse(self.root.exists())
        self.link.write_text('foreign shortcut')
        self.call(OLD, 'Install','-Startup', code=11)
        self.assertEqual(self.link.read_text(), 'foreign shortcut')
        self.assertFalse(self.root.exists())
        self.link.unlink()
        # A path component occupied by another file cannot be used as a directory.
        (self.local/'1C-MCP-Toolkit').write_text('keep')
        self.call(OLD, 'Install',code=11)
        self.assertEqual((self.local/'1C-MCP-Toolkit').read_text(), 'keep')
        self.assertFalse(self.root.exists())


if __name__ == '__main__':
    unittest.main()
