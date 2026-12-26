"""Legacy readers must not reinterpret protected results on a downgrade."""
import importlib.util
from pathlib import Path
import sqlite3
import sys
import unittest


@unittest.skipUnless(sys.platform == "win32", "Windows rollback checker")
class ReceiptRollbackTest(unittest.TestCase):
    def test_old_layout_short_result_and_retained_proof(self):
        spec = importlib.util.spec_from_file_location(
            "check_rollback", Path(__file__).resolve().parents[1] / "go-proxy/check_rollback.py"
        )
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        con = sqlite3.connect(":memory:")
        self.addCleanup(con.close)
        con.executescript("""
            CREATE TABLE operations(state TEXT,result TEXT,error_code TEXT);
            INSERT INTO operations VALUES('succeeded','{}',NULL);
        """)
        module.check_receipt_compatibility(con)
        con.execute("ALTER TABLE operations ADD COLUMN execution_outcome TEXT")
        con.execute("UPDATE operations SET execution_outcome=state")
        module.check_receipt_compatibility(con)
        con.execute("UPDATE operations SET result=NULL,error_code='result_storage_quota'")
        with self.assertRaisesRegex(ValueError, "incompatible operation outcome"):
            module.check_receipt_compatibility(con)
        con.execute("UPDATE operations SET result='{}',error_code=NULL")
        for col in ("ack_pending", "internal_read", "short_allowed", "reserve_bytes"):
            con.execute(f"ALTER TABLE operations ADD COLUMN {col} INTEGER DEFAULT 1")
            with self.assertRaisesRegex(ValueError, "incompatible operation receipt"):
                module.check_receipt_compatibility(con)
            con.execute(f"UPDATE operations SET {col}=0")
        for table in ("http_delivery", "dvc_delivery", "http_result_ack", "dvc_review"):
            con.execute(f"CREATE TABLE {table}(operation TEXT)")
            con.execute(f"INSERT INTO {table} VALUES('id')")
            with self.assertRaisesRegex(ValueError, "current reader"):
                module.check_receipt_compatibility(con)
            con.execute(f"DELETE FROM {table}")
