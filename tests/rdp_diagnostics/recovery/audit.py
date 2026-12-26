"""Compare the test DVC journal, monitor and independent terminal counts. No requests sent."""
import argparse
import base64
import binascii
from contextlib import closing
import hashlib
import json
from pathlib import Path
import sqlite3
import time
import uuid


def require(ok, label):
    if not ok:
        raise ValueError(label)


def digest(value):
    return hashlib.sha256(value.encode("utf-8")).hexdigest()


def request_hash(args):
    # Match encoding/json on the two string arguments of execute_code. Waiting is not a parameter.
    params = {"code": args["code"].strip(), "execution_context": args["execution_context"]}
    raw = json.dumps({"params": params, "tool": "execute_code"}, ensure_ascii=False, separators=(",", ":"))
    return digest(raw.replace("<", "\\u003c").replace(">", "\\u003e").replace("&", "\\u0026"))


def read_only(path):
    require(path.resolve() == path and path.is_file(), "Missing stand database or unexpected link")
    db = sqlite3.connect(path.as_uri() + "?mode=ro", uri=True, timeout=1)
    db.row_factory = sqlite3.Row
    db.execute("PRAGMA query_only=ON")
    db.execute("BEGIN")
    return db


def receipt(row, state):
    require(row["state"] == state and row["execution_outcome"] == state, "Unexpected recorded outcome")
    body = row["result"]
    require(body and len(body.encode()) == row["result_bytes"] and digest(body) == row["digest"],
            "Missing or mismatched receipt")
    require(row["ack_pending"] == 0 and row["reserve_bytes"] == 0, "Still waiting for ACK/Ready")
    payload = json.loads(body)
    require(payload["id"] == row["id"] and payload["success"] is (state == "succeeded"), "Wrong result")
    return payload


def wait_for_issue(pc, mode):
    trial = json.loads((pc / "manifest.json").read_text(encoding="utf-8"))["trials"][mode]
    expected = "awaiting_approval" if mode == "dialog" else "running"
    deadline = time.monotonic() + 150
    print("Watching", trial["channel"], expected, flush=True)
    while time.monotonic() < deadline:
        with closing(read_only(pc / "state/rdp/operations.sqlite3")) as db:
            row = db.execute("SELECT state FROM operations WHERE channel=? AND request_key=?",
                             (trial["channel"], trial["key"])).fetchone()
        if row:
            if row[0] == expected:
                return
            require(row[0] in ("queued", "awaiting_approval"), "Missed interruption window")
        time.sleep(.2)
    raise TimeoutError("Check original request; do not repeat")


def check(pc, mode, phase, evidence=""):
    meta = json.loads((pc / "manifest.json").read_text(encoding="utf-8"))
    trial = meta["trials"][mode]
    key, name = trial["key"], trial["channel"]
    require(uuid.UUID(hex=key).hex == key and name == f"test084-{key[:12]}-{mode}", "Not a trial")
    expected = json.loads((pc / (mode + ".json")).read_text(encoding="utf-8"))["execute_code_operation"]
    require(expected["request_id"] == key, "Changed request")
    state = pc / "state"
    with closing(read_only(state / "rdp/operations.sqlite3")) as db:
        row, = db.execute("""
            SELECT o.*, d.delivery,d.origin,d.digest,d.binding,b.generation,b.principal,b.db,p.id AS proxy
            FROM operations o JOIN dvc_delivery d ON d.operation=o.id
            JOIN dvc_binding b ON b.binding=d.binding AND b.name=o.channel COLLATE BINARY AND b.bound=1
            JOIN dvc_profile p ON p.singleton=1
            WHERE o.channel=? AND o.request_key=? AND o.tool='execute_code'""", (name, key))
        require(row["fingerprint"] == request_hash(expected), "Other code or arguments")
        require(db.execute("SELECT count(*) FROM operations WHERE channel=? AND tool='execute_code'",
                           (name,)).fetchone()[0] == 1, "Unexpected extra execution request")
        history_key = "dvc:" + digest(":".join([row[k] for k in ("proxy", "binding", "principal", "db")] + [name]))
        operation = row["id"]
        identity = {"operation": operation, "scope": history_key, "delivery": row["delivery"],
                    "origin": row["origin"], "fingerprint": row["fingerprint"]}
        review = db.execute("SELECT * FROM dvc_review WHERE operation=?", (operation,)).fetchone()
        missing = mode in ("early", "missing")
        phases = ["armed", "offline"] + (["locked", "reviewed"] if missing else []) + ["final"]
        require(phase in phases, "This case must recover without review")
        for previous in phases[:phases.index(phase)]:
            original = json.loads((pc / f"{mode}-{previous}.proof").read_text(encoding="ascii"))
            require(original == identity, "Operation, profile, binding, database, principal or delivery changed")
        if phase in ("reviewed", "final") and missing:
            require(review and all(review[k] == identity[k] for k in ("delivery", "origin", "fingerprint"))
                    and review["binding"] == row["binding"] and
                    (review["closed_at"] is not None) == (phase == "final"), "Review is absent, wrong or premature")
        else:
            require(review is None, "Unexpected manual intervention")
        if phase in ("reviewed", "final"):
            count = 0 if mode == "dialog" else 1
            committed = 0 if mode == "early" else count
            tag = "Inspect" if phase == "reviewed" else "Finish"
            require(evidence == f"{key}/{tag}/{count}/{committed}", "Wrong entry or committed row count")
        if phase != "final":
            expected_state = "awaiting_approval" if mode == "dialog" else "running"
            require(row["state"] == (expected_state if phase == "armed" else "unknown"), "Wrong interruption phase")
            require(row["event_seq"] == (1 if mode == "dialog" else 2), "Wrong execution stage")
            require(not row["result_bytes"] and row["result"] is None and row["digest"] is None,
                    "Already received a result")
            if phase == "armed":
                require(row["generation"] == row["origin"], "Not the original connection")
            elif phase in ("locked", "reviewed"):
                require(row["generation"] != row["origin"], "Cold reconnection has not been attempted")
        else:
            require(row["generation"] != row["origin"], "No new DVC generation")
            if missing:
                require(row["state"] == "unknown" and row["error_code"] == "reconciled_unknown"
                        and row["execution_outcome"] in (None, "unknown") and row["result"] is None
                        and row["digest"] == "reviewed_no_result"
                        and not any(row[k] for k in ("result_bytes", "ack_pending", "reserve_bytes")),
                        "Unknown execution was altered or not reconciled")
            elif mode == "dialog":
                require(receipt(row, "rejected")["rejection_reason"] == "approval_stale",
                        "Expected an invalidated confirmation")
            else:
                require(receipt(row, "succeeded")["data"] == 42, "Saved result lost")
            control, = db.execute("""SELECT o.*,d.digest,d.origin FROM operations o
                JOIN dvc_delivery d ON d.operation=o.id WHERE o.channel=? AND o.request_key=?
                AND d.binding=? AND o.tool='execute_query'""", (name, key + "-read", row["binding"]))
            require(control["origin"] == row["generation"] and control["created"] > row["created"] and
                    receipt(control, "succeeded")["data"] == [{"Контроль": 84}], "No new read on the same channel")
    if phase == "final":
        path = state / f"1C-MCP-Toolkit-monitor-{int(meta['port'])}/calls.sqlite3"
        with closing(read_only(path)) as history:
            events = history.execute("""SELECT json_extract(CAST(record AS TEXT),'$.Order')
                FROM calls WHERE channel=? AND operation=?""", (history_key, operation))
            stages = [stage for event in events for stage in json.loads(event[0])]
        require(stages.count("dispatched") == 1 and "reused" in stages and "delivery_unknown" in stages,
                "Monitor must show one dispatch, loss of delivery and reuse of the original key")
        require(("reconciled" in stages) == missing, "Wrong monitor reconciliation")
    target = pc / f"{mode}-{phase}.proof"
    with target.open("x", encoding="ascii") as proof:
        json.dump(identity, proof)
    print(mode, phase, operation, row["state"], "OK")



def confirmed_file_receipt(value):
    # ack_reaped implies negotiated v1, whose digest covers the original wire bytes.
    if not isinstance(value, str) or not value.startswith("v1:"):
        return False
    try:
        raw = base64.b64decode(value[3:], validate=True)
    except (ValueError, binascii.Error):
        return False
    return len(raw) == 32 and base64.b64encode(raw).decode("ascii") == value[3:]


def check_file(pc, terminal, phase):
    """Read only the named trial's journal, receipts, monitor events and terminal counters."""
    phases = ["armed", "offline", "final"]
    require(phase in phases and terminal and terminal.name == "Terminal", "Expected this trial's Terminal folder")
    meta = json.loads((pc / "manifest.json").read_text(encoding="utf-8"))
    require(json.loads((terminal / "manifest.json").read_text(encoding="utf-8")) == meta, "Wrong terminal")
    trial = meta["trials"]["disk"]
    name, key = trial["channel"], trial["key"]
    require(uuid.UUID(hex=key).hex == key and name == f"test084-{key[:12]}-disk", "Wrong disk trial")
    raw = json.loads((pc / "disk.json").read_text(encoding="utf-8"))["execute_code_operation"]
    require(raw["request_id"] == key and raw["execution_context"] == "server", "Wrong request")
    params = {"code": raw["code"].strip(), "execution_context": "server"}
    expected = digest(json.dumps({"params": params, "tool": "execute_code"}, separators=(",", ":"), ensure_ascii=False))
    lines = (terminal / "disk.log").read_text(encoding="utf-8-sig").splitlines()
    marks = [x.split(" ", 3)[3] for x in lines if x.split(" ")[1:3] == [name, key]]
    started, = [x for x in marks if x.startswith("Start started pid=")]
    pid = int(started.split("=")[-1])
    committed, = [x for x in marks if x.startswith("Start commit observed.")]
    require(marks.index(started) < marks.index(committed), "No commit on this form")
    state = pc / "state"
    with closing(read_only(state / "operations.sqlite3")) as db:
        row, = db.execute("SELECT * FROM operations WHERE channel=? AND tool='execute_code'", (name,))
        require(row["request_key"] == key and row["fingerprint"] == expected, "Wrong operation or arguments")
        issue, = db.execute("SELECT * FROM file_dispatch WHERE channel=? AND tool='execute_code'", (name,))
        session, generation = db.execute("SELECT session,generation FROM file_channel WHERE channel=?", (name,)).fetchone()
        require(issue["operation_id"] == issue["id"] == row["id"] and issue["session"] == session,
                "Operation and file dispatch do not match")
        identity = dict(operation=row["id"], session=session, generation=generation, issue=issue["fingerprint"],
                        fingerprint=expected, pid=pid)
        for prior in phases[:phases.index(phase)]:
            require(json.loads((pc / f"disk-{prior}.proof").read_text(encoding="ascii")) == identity,
                    "Changed operation, session, generation, form or dispatch")
        if phase != "final":
            require(row["state"] == "running" and row["result"] is None and not row["result_bytes"] and
                    issue["state"] == "published" and not issue["receipt"] and not issue["ack_reaped"],
                    "Missed the interval between commit and receipt")
        else:
            reconnect, = [x for x in marks if x.startswith(("Start WTS reconnected ", "Inspect WTS active after cut "))]
            delayed = reconnect.startswith("Inspect ")
            prefix = (f"Inspect WTS active after cut pid={pid} age=" if delayed
                      else f"Start WTS reconnected pid={pid} seconds=")
            count = ("Inspect" if delayed else "Start") + " entries=1 rows=1"
            require(reconnect.startswith(prefix) and int(reconnect[len(prefix):]) >= (600 if delayed else 5)
                    and marks.index(committed) < marks.index(reconnect) <
                    marks.index(count) < marks.index("Finish entries=1 rows=1"),
                    "No live reconnect and independent before/after counts")
            body = json.loads(row["result"])
            require(row["state"] == row["execution_outcome"] == "succeeded" and body["success"] is True and
                    body["data"] == 42 and len(row["result"].encode()) == row["result_bytes"] and
                    not row["reserve_bytes"] and not row["ack_pending"], "Wrong or incomplete result")
            control, = db.execute("SELECT * FROM file_dispatch WHERE channel=? AND tool='execute_query'", (name,))
            require(control["session"] == session and control["created"] > issue["created"],
                    "Expected a fresh query on the original session")
            for item in (issue, control):
                require(item["state"] == "finished" and item["cleaned"] and item["ack_reaped"]
                        and confirmed_file_receipt(item["receipt"]) and not item["reason"], "Unconfirmed file delivery")
    if phase == "final":
        with closing(read_only(state / f"1C-MCP-Toolkit-monitor-{int(meta['port'])}/calls.sqlite3")) as history:
            stages = [stage for event in history.execute(
                "SELECT record FROM calls WHERE channel=? AND (operation=? OR job=?)",
                (name, row["id"], row["id"])) for stage in json.loads(event[0])["Order"]]
            require(stages.count("dispatched") == 1 and "reused" in stages, "Missing evidence for repeat by key")
    with (pc / f"disk-{phase}.proof").open("x", encoding="ascii") as proof:
        json.dump(identity, proof)
    print("disk", phase, row["id"], row["state"], "OK")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=["dialog", "saved", "missing", "early", "disk"])
    parser.add_argument("--terminal", type=Path, help="Disk trial only. Exact Terminal kit directory on the PC.")
    parser.add_argument("--pc", type=Path, help="PC kit directory if running from the source tree")
    parser.add_argument("phase", choices=["armed", "offline", "locked", "reviewed", "final"])
    parser.add_argument("--proof", default="", help="Single line printed by terminal.ps1 Inspect or Finish")
    args = parser.parse_args()
    base = args.pc.resolve() if args.pc else Path(__file__).resolve().parent
    if args.mode == "disk":
        check_file(base, args.terminal, args.phase)
    else:
        if args.phase == "armed":
            wait_for_issue(base, args.mode)
        check(base, args.mode, args.phase, args.proof)
