"""Offline negative and positive controls. Only synthetic SQLite files in .local."""
from contextlib import closing
import base64
import json
from pathlib import Path
import re
import sqlite3
import tempfile
import unittest
import uuid

import audit
import idle_report
import prepare


def schema(file, name):
    text = (prepare.ROOT / "go-proxy" / file).read_text(encoding="utf-8")
    return re.search(r"const " + name + r"\s*=\s*" + chr(96) + "([^" + chr(96) + "]+)", text)[1]


class IdleLauncher(unittest.TestCase):
    def test_confirmation_adds_only_two_files(self):
        with tempfile.TemporaryDirectory(dir=prepare.LOCAL, prefix="mock-idle-") as tmp:
            folder = Path(tmp)
            prepare.idle_confirmation(folder)
            self.assertEqual({p.name for p in folder.iterdir()}, {"idle-confirm.ps1", "idle-confirm.cmd"})
            command = (folder / "idle-confirm.cmd").read_text(encoding="ascii")
            self.assertIn('"%~dp0idle-confirm.ps1" -Case idle -Step Confirm -AllowToolkitDrive -BenchOnly', command)
            self.assertNotIn("-AllowTestClientStop", command)
            self.assertNotIn("-BatchId", command)
            script = folder / "idle-confirm.ps1"
            self.assertTrue(script.read_bytes().startswith(b"\xef\xbb\xbf"))
            self.assertEqual(script.read_text(encoding="utf-8-sig"),
                             (prepare.HERE / "terminal.ps1").read_text(encoding="utf-8-sig"))
            with self.assertRaises(FileExistsError):
                prepare.idle_confirmation(folder)
            with self.assertRaises(ValueError):
                prepare.launcher(folder, "idle", "Confirm")
            with self.assertRaises(ValueError):
                prepare.launcher(folder, "disk", "Confirm", bench=True)


class MeasurementReport(unittest.TestCase):
    def test_all_measurements_required(self):
        line = "idle_result n={} mode={} round={} sec=8.1 cpu=0.3 sql=7 read=9 write=3 other=3 ms=[{}]"
        rows = [line.format(n, mode, run + 1, " ".join(str(run * 8 + k) for k in range(1, 9)))
                for n in (1, 10, 50) for mode in idle_report.MODES for run in range(3)]
        end = "246 distinct queries and receipts. Returned to fixed polling.\n--- PASS: TestFileIdleRedirected (230.00s)"
        table = idle_report.summary("\n".join(rows + [end]))
        self.assertEqual(table.count("| 12.50 | 23.00 | 8.00–24.00 |"), 9)
        for invalid in (rows, rows[:-1] + [end], rows + [rows[0], end], rows + ["--- FAIL:", end]):
            with self.assertRaises(ValueError):
                idle_report.summary("\n".join(invalid))


class Recovery(unittest.TestCase):
    def setUp(self):
        prepare.LOCAL.mkdir(exist_ok=True)
        self.assertEqual(prepare.LOCAL.resolve(), prepare.LOCAL)
        self.tmp = tempfile.TemporaryDirectory(dir=prepare.LOCAL, prefix="mock-recovery-")
        self.addCleanup(self.tmp.cleanup)
        self.pc = Path(self.tmp.name)
        self.key = uuid.uuid4().hex
        self.op = str(uuid.uuid4())
        self.original = str(uuid.uuid4())
        self.bind = str(uuid.uuid4())
        self.proxy = str(uuid.uuid4())
        self.delivery = str(uuid.uuid4())
        self.later = str(uuid.uuid4())
        journal = self.pc / "state/rdp/operations.sqlite3"
        journal.parent.mkdir(parents=True)
        self.db = sqlite3.connect(journal, isolation_level=None)
        self.addCleanup(self.db.close)
        text = (prepare.ROOT / "go-proxy/journal.go").read_text(encoding="utf-8")
        operations = re.search(r"CREATE TABLE IF NOT EXISTS operations \(.*?\);", text, re.S)[0]
        self.db.executescript(operations)
        for column in ("event_seq", "execution_outcome", "rejection_reason", "reserve_bytes", "ack_pending"):
            self.db.execute("ALTER TABLE operations ADD COLUMN " + column + " " + re.search(
                r'\{"' + column + r'", "([^"]+)"\}', text)[1])
        self.db.executescript(schema("dvc_windows.go", "dvcSchema") + schema("dvc_recovery_windows.go", "dvcReviewSchema"))
        self.db.execute("INSERT INTO dvc_profile VALUES(1,?)", (self.proxy,))

    def begin(self, mode):
        self.mode = mode
        self.name = f"test084-{self.key[:12]}-{mode}"
        prepare.write(self.pc / "manifest.json", {"port": 6184, "trials": {mode: {"channel": self.name, "key": self.key}}})
        payload = prepare.commands(self.key, mode == "early")
        if mode == "early":
            self.assertNotIn("НачатьТранзакцию()", payload["execute_code_operation"]["code"])
        self.assertNotIn("@RUN@", payload["execute_code_operation"]["code"])
        prepare.write(self.pc / (mode + ".json"), payload)
        fp = audit.request_hash(payload["execute_code_operation"])
        self.db.execute("INSERT INTO dvc_binding VALUES(?,?,'tester','db',?,1)", (self.name, self.bind, self.original))
        stage, seq = ("awaiting_approval", 1) if mode == "dialog" else ("running", 2)
        self.db.execute("""INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,event_seq)
            VALUES(?,?,?,?,'execute_code',?,1,1,?)""", (self.op, self.name, self.key, fp, stage, seq))
        self.db.execute("INSERT INTO dvc_delivery VALUES(?,?,?,?,NULL)", (self.op, self.bind, self.delivery, self.original))
        audit.wait_for_issue(self.pc, mode)
        audit.check(self.pc, mode, "armed")
        self.db.execute("UPDATE operations SET state='unknown', error_code='reconciling'")
        audit.check(self.pc, mode, "offline")

    def review(self):
        check = "1/0" if self.mode == "early" else "1/1"
        with self.assertRaises(ValueError):
            audit.check(self.pc, self.mode, "locked")
        self.db.execute("UPDATE dvc_binding SET generation=?", (str(uuid.uuid4()),))
        audit.check(self.pc, self.mode, "locked")
        with self.assertRaises(ValueError):
            audit.check(self.pc, self.mode, "reviewed", f"{self.key}/Inspect/{check}")
        self.db.execute("""INSERT INTO dvc_review SELECT id,binding,delivery,origin,fingerprint,1,NULL
                        FROM operations JOIN dvc_delivery ON id=operation""")
        audit.check(self.pc, self.mode, "reviewed", f"{self.key}/Inspect/{check}")
        self.db.execute("UPDATE dvc_review SET closed_at=2")
        self.db.execute("UPDATE operations SET error_code='reconciled_unknown'")
        self.db.execute("UPDATE dvc_delivery SET digest='reviewed_no_result'")

    def resume(self, reused=True):
        self.db.execute("UPDATE dvc_binding SET generation=?", (self.later,))
        if self.mode not in ("missing", "early"):
            state = "succeeded" if self.mode == "saved" else "rejected"
            raw = json.dumps({"success": True, "data": 42, "id": self.op} if state == "succeeded" else
                             {"success": False, "id": self.op, "rejection_reason": "approval_stale"})
            self.db.execute("UPDATE operations SET state=?,execution_outcome=?,result=?,result_bytes=?",
                            (state, state, raw, len(raw.encode())))
            self.db.execute("UPDATE dvc_delivery SET digest=?", (audit.digest(raw),))
        raw = json.dumps({"success": True, "data": [{"Контроль": 84}], "id": "read"})
        self.db.execute("""INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,
            execution_outcome,result,result_bytes) VALUES('read',?,?,'control','execute_query','succeeded',2,2,'succeeded',?,?)""",
                        (self.name, self.key + "-read", raw, len(raw.encode())))
        self.db.execute("INSERT INTO dvc_delivery VALUES('read',?,'read',?,?)", (self.bind, self.later, audit.digest(raw)))
        calls = self.pc / "state/1C-MCP-Toolkit-monitor-6184/calls.sqlite3"
        calls.parent.mkdir()
        with closing(sqlite3.connect(calls, isolation_level=None)) as history:
            history.execute("CREATE TABLE calls(channel,operation,record)")
            stages = ["dispatched", "delivery_unknown"]
            if self.mode in ("missing", "early"):
                stages.append("reconciled")
            events = [stages, ["reused" if reused else "dispatched"]]
            for order in events:
                key = "dvc:" + audit.digest(":".join((self.proxy, self.bind, "tester", "db", self.name)))
                history.execute("INSERT INTO calls VALUES(?,?,?)", (key, self.op, json.dumps(dict(Order=order)).encode()))

    def final(self, counts="1/1"):
        audit.check(self.pc, self.mode, "final", f"{self.key}/Finish/{counts}")


    def file_issue(self):
        self.name = f"test084-{self.key[:12]}-disk"
        self.terminal = self.pc / "Terminal"
        self.terminal.mkdir()
        meta = {"port": 6184, "trials": {"disk": {"channel": self.name, "key": self.key}}}
        prepare.write(self.pc / "manifest.json", meta)
        prepare.write(self.terminal / "manifest.json", meta)
        payload = prepare.commands(self.key)
        prepare.write(self.pc / "disk.json", payload)
        raw = payload["execute_code_operation"]
        args = {"params": {"code": raw["code"], "execution_context": "server"}, "tool": "execute_code"}
        fp = audit.digest(json.dumps(args, ensure_ascii=False, separators=(",", ":")))
        self.file_db = sqlite3.connect(self.pc / "state/operations.sqlite3", isolation_level=None)
        self.addCleanup(self.file_db.close)
        self.db.backup(self.file_db)
        self.file_db.executescript(schema("dispatch_windows.go", "dispatchSchema"))
        for col in ("reason TEXT DEFAULT ''", "receipt TEXT DEFAULT ''", "ack_reaped INTEGER DEFAULT 0"):
            self.file_db.execute("ALTER TABLE file_dispatch ADD COLUMN " + col)
        self.file_db.execute("INSERT INTO file_channel VALUES(?,?,1)", (self.name, self.original))
        self.file_db.execute("""INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated)
            VALUES(?,?,?,?,'execute_code','running',1,1)""", (self.op, self.name, self.key, fp))
        self.file_db.execute("""INSERT INTO file_dispatch(channel,session,id,role,tool,risk,operation_id,
            fingerprint,expires_at,state,created,updated) VALUES(?,?,?,'active','execute_code','code',?,
            'issued','later','published',1,1)""", (self.name, self.original, self.op, self.op))
        self.log_marks("Start started pid=7", "Start commit observed. Disconnect mstsc now")
        audit.check_file(self.pc, self.terminal, "armed")
        audit.check_file(self.pc, self.terminal, "offline")

    def log_marks(self, *marks):
        with (self.terminal / "disk.log").open("a", encoding="utf-8") as stream:
            for mark in marks:
                stream.write(f"stamp {self.name} {self.key} {mark}\n")

    def file_resume(self, *events):
        self.log_marks(*(events or ("Start WTS reconnected pid=7 seconds=12", "Start entries=1 rows=1")),
                       "Finish entries=1 rows=1")
        result = json.dumps(dict(success=True, data=42))
        self.file_db.execute("UPDATE operations SET state='succeeded',execution_outcome='succeeded',result=?,result_bytes=?",
                             (result, len(result)))
        self.file_db.execute("""INSERT INTO file_dispatch(channel,session,id,role,tool,risk,
            fingerprint,expires_at,state,created,updated) VALUES(?,?,'read','active','execute_query','query',
            'control','later','finished',2,2)""", (self.name, self.original))
        ack = "v1:" + base64.b64encode(bytes(range(32))).decode("ascii")
        self.file_db.execute("UPDATE file_dispatch SET state='finished',cleaned=1,ack_reaped=1,receipt=?", (ack,))
        calls = self.pc / "state/1C-MCP-Toolkit-monitor-6184/calls.sqlite3"
        calls.parent.mkdir()
        with closing(sqlite3.connect(calls, isolation_level=None)) as history:
            history.execute("CREATE TABLE calls(channel,operation,job,record)")
            for order in [["dispatched"], ["reused"]]:
                history.execute("INSERT INTO calls VALUES(?,?,?,?)", (self.name, self.op, self.op, json.dumps(dict(Order=order))))

    def test_redirected_file(self):
        self.file_issue()
        self.file_resume()
        audit.check_file(self.pc, self.terminal, "final")

    def test_negotiated_file_receipt(self):
        for value in (None, "a"*64, "v2:" + "A"*43 + "=", "v1:" + "."*44,
                      "v1:" + "A"*44, "v1:" + "A"*42 + "B="):
            self.assertFalse(audit.confirmed_file_receipt(value))

    def test_expired_watcher_same_process(self):
        self.file_issue()
        self.file_resume("Inspect WTS active after cut pid=7 age=680", "Inspect entries=1 rows=1")
        path = self.terminal / "disk.log"
        original = path.read_text(encoding="utf-8")
        for bad in ("pid=8 age=680", "pid=7 age=59"):
            path.write_text(original.replace("pid=7 age=680", bad), encoding="utf-8")
            with self.assertRaises(ValueError):
                audit.check_file(self.pc, self.terminal, "final")
        path.write_text(original, encoding="utf-8")
        audit.check_file(self.pc, self.terminal, "final")

    def test_redirected_ack_and_generation(self):
        self.file_issue()
        self.file_resume()
        self.file_db.execute("UPDATE file_dispatch SET ack_reaped=0")
        with self.assertRaises(ValueError):
            audit.check_file(self.pc, self.terminal, "final")
        self.file_db.execute("UPDATE file_dispatch SET ack_reaped=1")
        self.file_db.execute("UPDATE file_channel SET generation=2")
        with self.assertRaises(ValueError):
            audit.check_file(self.pc, self.terminal, "final")

    def test_batch_kit(self):
        stand = self.pc / "kit"
        pc, terminal = stand / "PC", stand / "Terminal"
        pc.mkdir(parents=True)
        terminal.mkdir()
        prepare.stage(6184, stand, {}, parallel=True, batch=True)
        self.assertEqual((terminal / "worker084.ps1").read_bytes()[:3], b"\xef\xbb\xbf")
        self.assertIn("InspectResume", (terminal / "batch-resume.cmd").read_text(encoding="ascii"))
        self.assertTrue((terminal / "batch-finish.cmd").is_file())
        self.assertTrue((terminal / "missing-resume.cmd").is_file())
        self.assertTrue((terminal / "disk-inspect.cmd").is_file())
        self.assertIn("-BenchOnly", (terminal / "idle-bench.cmd").read_text(encoding="ascii"))
        self.assertIn("-Step Confirm -AllowToolkitDrive -BenchOnly",
                      (terminal / "idle-confirm.cmd").read_text(encoding="ascii"))
        for name in ("dialog", "saved", "missing", "disk", "early"):
            data = json.loads((pc / f"{name}.json").read_text(encoding="utf-8"))
            code = data["execute_code_operation"]["code"]
            coordinated = name in ("saved", "missing", "disk")
            self.assertEqual("cutoff084.flag" in code, coordinated)
            self.assertEqual("request_id" in data["execute_query"], name != "disk")
            self.assertEqual((terminal / (name + ".cmd")).is_file(), name == "early")
            if coordinated:
                self.assertLess(code.index("commit084.flag"), code.index("cutoff084.flag"))
                self.assertLess(code.index("cutoff084.flag"), code.index("reply084.flag"))

    def test_saved(self):
        self.begin("saved")
        self.resume()
        self.final()

    def test_stale_confirmation(self):
        self.begin("dialog")
        self.resume()
        with self.assertRaises(ValueError):
            self.final()
        self.final("0/0")

    def test_no_result(self):
        self.begin("missing")
        self.review()
        self.resume()
        self.final()

    def test_early_no_write(self):
        self.begin("early")
        self.review()
        self.resume()
        with self.assertRaises(ValueError):
            self.final()
        self.final("1/0")

    def test_review_is_not_delivery(self):
        self.begin("missing")
        self.review()
        self.resume()
        self.db.execute("UPDATE operations SET state='succeeded' WHERE id=?", (self.op,))
        with self.assertRaises(ValueError):
            self.final()

    def test_second_dispatch(self):
        self.begin("saved")
        self.resume(reused=False)
        with self.assertRaises(ValueError):
            self.final()

    def test_corrupt_result(self):
        self.begin("saved")
        self.resume()
        self.db.execute("UPDATE operations SET result=replace(result,'42','44') WHERE id=?", (self.op,))
        with self.assertRaises(ValueError):
            self.final()

    def test_changed_binding(self):
        self.begin("saved")
        self.resume()
        self.db.execute("UPDATE dvc_binding SET principal='stranger'")
        with self.assertRaises(ValueError):
            self.final()

    def test_without_reconnect_or_wrong_ack(self):
        self.begin("saved")
        self.resume()
        self.db.execute("UPDATE dvc_binding SET generation=?", (self.original,))
        with self.assertRaises(ValueError):
            self.final()
        self.db.execute("UPDATE dvc_binding SET generation=?", (self.later,))
        self.db.execute("UPDATE operations SET ack_pending=1")
        with self.assertRaises(ValueError):
            self.final()


if __name__ == "__main__":
    unittest.main()
