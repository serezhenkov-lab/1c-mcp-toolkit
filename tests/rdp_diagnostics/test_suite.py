"""Test the host's sequencing contract without 1C, a proxy or a redirected drive."""
import asyncio
import hashlib
import host
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import suite


class SequenceTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        override = patch.object(suite, "ROOT", self.root)
        override.start()
        self.addCleanup(override.stop)
        files = {}
        for name in ("baseline.exe", "Baseline.epf", "probe-proxy.exe", "Probe.epf"):
            (self.root / name).write_bytes(b"fixture")
            files[name] = hashlib.sha256(b"fixture").hexdigest()
        suite.write(self.root / "manifest.json", {"files": files, "check_clock_request": True})
        self.runs = self.root / "runs"

    def test_sequence(self):
        commands = []

        def complete(command, cwd, check):
            self.assertTrue(check)
            self.assertEqual(cwd, self.runs / str(len(commands) + 1))
            if commands:
                self.assertTrue((self.runs / str(len(commands)) / "stop").exists())
            commands.append(command[command.index("--suite-client") + 1:])
            suite.write(cwd / "start.json", {"id": cwd.name})
            (cwd / "client.done").write_text(cwd.name, encoding="ascii")

        with patch.object(suite.subprocess, "run", complete):
            suite.main(False)
        self.assertEqual(commands, [[], ["--load", "before"], ["--load", "after"], ["--deadline"],
                                    ["--interrupt", "before"], ["--interrupt", "after"]])
        self.assertEqual(suite.read(self.runs / "summary.json")["state"], "passed")
        with self.assertRaises(FileExistsError):
            suite.prepare()

    def test_host_failure_stops_suite(self):
        with patch.object(suite.subprocess, "run", side_effect=subprocess.CalledProcessError(1, "host")) as run:
            with self.assertRaises(subprocess.CalledProcessError):
                suite.main(False)
        run.assert_called_once()
        self.assertTrue((self.runs / "stop").exists())
        self.assertTrue((self.runs / "1" / "stop").exists())
        self.assertEqual(suite.read(self.runs / "summary.json")["state"], "failed")

    def test_wrong_client_cannot_advance(self):
        def stale(command, cwd, check):
            suite.write(cwd / "start.json", {"id": "current"})
            (cwd / "client.done").write_text("previous", encoding="ascii")

        with patch.object(suite.subprocess, "run", side_effect=stale) as run:
            with self.assertRaisesRegex(RuntimeError, "acknowledgement"):
                suite.main(False)
        run.assert_called_once()
        self.assertEqual(suite.read(self.runs / "summary.json")["passed"], [])

    def test_bad_hash_fails_before_start(self):
        (self.root / "Probe.epf").write_bytes(b"changed")
        with self.assertRaisesRegex(RuntimeError, "Bad hash"):
            suite.prepare()
        self.assertFalse(self.runs.exists())

    def test_rename_retries_only_while_running(self):
        session = self.root / "session"
        session.mkdir()
        (session / "id.running").touch()
        offline = self.root / "offline"
        with patch.object(Path, "rename", side_effect=[PermissionError(), None]) as rename:
            asyncio.run(host.hide_session(session, offline, "id"))
            self.assertEqual(rename.call_count, 2)
        (session / "id.response.json").touch()
        with self.assertRaisesRegex(RuntimeError, "Missed start"):
            asyncio.run(host.hide_session(session, offline, "id"))
        self.assertFalse(offline.exists())

    def test_partial_series(self):
        def complete(command, cwd, check):
            suite.write(cwd / "start.json", {"id": cwd.name})
            (cwd / "client.done").write_text(cwd.name, encoding="ascii")
        with patch.object(suite.subprocess, "run", side_effect=complete) as run:
            suite.main(False, 4)
        self.assertEqual(run.call_count, 3)
        self.assertEqual(suite.read(self.runs / "summary.json")["passed"],
                         ["deadline", "interrupt_before", "interrupt_after"])


if __name__ == "__main__":
    unittest.main()
