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
import trace_report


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

    def test_timings(self):
        manifest = suite.read(self.root / "manifest.json")
        (self.root / "Trace.epf").write_bytes(b"fixture")
        manifest["files"]["Trace.epf"] = hashlib.sha256(b"fixture").hexdigest()
        suite.write(self.root / "manifest.json", manifest)

        def complete(command, cwd, check):
            suite.write(cwd / "start.json", {"id": cwd.name})
            (cwd / "client.done").write_text(cwd.name, encoding="ascii")

        with patch.object(suite.subprocess, "run", side_effect=complete) as run:
            suite.main(False, timings=True)
        self.assertEqual([c.args[0][-2:] for c in run.call_args_list],
                         [["--load", "trace"], ["--load", "control"]])
        self.assertEqual(suite.read(self.runs / "summary.json")["total"], 2)

    def test_invalid_trace(self):
        events = [dict(id="a", ms=2, stage="request"), dict(id="a", ms=1, stage="confirmed")]
        with self.assertRaisesRegex(ValueError, "backwards"):
            list(trace_report.client(events, ["a"]))
        events[1]["ms"] = 3
        with self.assertRaisesRegex(ValueError, "publication"):
            list(trace_report.client(events, ["a"]))
        with self.assertRaisesRegex(ValueError, "request"):
            list(trace_report.client(events, ["b"]))

    def test_paired_epf(self):
        manifest = suite.read(self.root / "manifest.json")
        for name in ("Reference.epf", "Trace.epf"):
            (self.root / name).write_bytes(name.encode())
            manifest["files"][name] = hashlib.sha256(name.encode()).hexdigest()
        suite.write(self.root / "manifest.json", manifest)

        def complete(command, cwd, check):
            self.assertEqual(command[-2:], ["--load", "trace"])
            expected = "Reference.epf" if cwd.name == "1" else "Trace.epf"
            self.assertEqual((cwd / "Trace.epf").read_bytes(), expected.encode())
            self.assertEqual(suite.read(cwd / "manifest.json")["files"]["Trace.epf"],
                             manifest["files"][expected])
            suite.write(cwd / "start.json", {"id": cwd.name})
            (cwd / "client.done").write_text(cwd.name, encoding="ascii")

        with patch.object(suite.subprocess, "run", side_effect=complete):
            suite.main(False, timings=True)
        self.assertEqual(suite.read(self.runs / "summary.json")["passed"], ["reference", "candidate"])

    def test_wait_for_client_does_not_start_proxy_on_timeout(self):
        with patch.object(suite.time, "monotonic", side_effect=[0, 2]), \
                patch.object(suite.subprocess, "run") as run:
            with self.assertRaisesRegex(RuntimeError, "Waiting for suite.ps1"):
                suite.main(False, wait_client=1)
        run.assert_not_called()
        self.assertTrue((self.runs / "stop").exists())

    def test_summary_replace_retries_only_for_the_launcher(self):
        dest = self.root / "summary.json"
        with patch.object(Path, "replace", side_effect=[PermissionError(), None]) as replace, \
                patch.object(host.time, "sleep") as sleep:
            host.write(dest, {"state": "running"})
            self.assertEqual(replace.call_count, 2)
            sleep.assert_called_once_with(.1)
        with patch.object(Path, "replace", side_effect=PermissionError()), \
                patch.object(host.time, "sleep") as sleep:
            with self.assertRaises(PermissionError):
                host.write(dest, {})
            self.assertEqual(sleep.call_count, 20)
            with self.assertRaises(PermissionError):
                host.write(self.root / "start.json", {})
            self.assertEqual(sleep.call_count, 20)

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
