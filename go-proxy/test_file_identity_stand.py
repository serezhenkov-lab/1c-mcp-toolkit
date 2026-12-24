"""Run on the Windows host with the redirected test disk."""
import os
from pathlib import Path
import shutil
import tempfile
import unittest
import uuid

if os.name == "nt":
    from file_identity_stand import physical_id, respond


@unittest.skipUnless(os.name == "nt", "Windows FileIdInfo")
class PhysicalIdentity(unittest.TestCase):
    def test_rename_copy_replacement_and_stale_answers(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            original = root / "base"
            original.mkdir()
            name = "1Cv8.1CD"
            (original / name).write_bytes(b"fixture")
            expected = physical_id(original / name)
            renamed = original.rename(root / "moved")
            self.assertEqual(expected, physical_id(renamed / name))
            first = renamed / f"id83-{uuid.uuid4().hex}.ask"
            first.touch()
            respond(renamed, expected)
            self.assertEqual(expected, first.with_suffix(".answer").read_text())
            shutil.copytree(renamed, original)
            other = physical_id(original / name)
            self.assertNotEqual(other, expected)
            second = original / f"id83-{uuid.uuid4().hex}.ask"
            second.touch()
            respond(renamed, expected)
            self.assertFalse(second.with_suffix(".answer").exists())
            respond(original, other)
            self.assertEqual(other, second.with_suffix(".answer").read_text())
            (original / name).replace(renamed / name)
            third = renamed / f"id83-{uuid.uuid4().hex}.ask"
            third.touch()
            with self.assertRaises(RuntimeError):
                respond(renamed, expected)
            self.assertFalse(third.with_suffix(".answer").exists())
