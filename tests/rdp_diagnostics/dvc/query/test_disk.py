"""Negative recovery tests with a simulated pipe. No running 1C instance needed."""
import hashlib
import importlib.util
from pathlib import Path
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("dvc_query_host", Path(__file__).with_name("host.py"))
host = importlib.util.module_from_spec(spec)
spec.loader.exec_module(host)


class RecoveryTest(unittest.TestCase):
    def setUp(self):
        self.saved = b'{"id":"test","status":200}'
        self.proof = {"hash": hashlib.sha256(self.saved).hexdigest().upper()}
        self.job = {"id": "test", "params": {"query": host.query}}

    def check_rejected(self, frames, reason):
        with patch.object(host.win32file, "WriteFile", side_effect=lambda _, data: (0, len(data))), \
                patch.object(host, "receive", side_effect=frames), patch.object(host, "put") as put:
            with self.assertRaisesRegex(RuntimeError, reason):
                host.fetch_saved(None, None, self.job, self.proof, 0, False)
            put.assert_not_called()

    def test_unknown_id(self):
        self.check_rejected([self.saved], "Unknown ID")

    def test_changed_disk_bytes(self):
        self.check_rejected([b"rejected", self.saved[:-1]], "Saved result changed")

    def test_changed_replay(self):
        self.check_rejected([b"rejected", self.saved, b"changed"], "Duplicate")

    def test_conflicting_parameters(self):
        self.check_rejected([b"rejected", self.saved, self.saved, self.saved], "Conflicting")

    def test_lost_before_ack(self):
        self.check_rejected([b"rejected", self.saved, self.saved, b"rejected", b""], "Result lost")


if __name__ == "__main__":
    unittest.main()
