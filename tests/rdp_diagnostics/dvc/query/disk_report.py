"""Verify a pair of disposable --disk runs without exporting process IDs."""
import csv
import json
import sys
from pathlib import Path


def require(ok, detail):
    if not ok:
        raise ValueError(detail)


def verify(folder, mode):
    def read(name):
        return (folder / name).read_text(encoding="utf-8-sig")

    def obj(name):
        return json.loads(read(name + ".json"))

    ready = obj("ready")
    require(ready["id"] == folder.name and ready["userChecked"], "Wrong preflight")
    require(read("closed") == "ok" and (folder / "sdk-complete").is_file(), "Incomplete run")
    before, after = obj("prepared"), obj("confirmed")
    restart = before.pop("pid") != after.pop("pid")
    require(restart == (mode == "crash"), "Unexpected 1C process")
    require(before == after and before["executions"] == 1, "Changed result or execution count")
    require(len(bytes.fromhex(before["hash"])) == 32, "Invalid SHA-256")
    recovery = obj("recovery")
    require(recovery["matched"] == 3 and recovery["rejected"] == 2, "Incomplete replay checks")
    require(recovery["changed"] == (restart and not ready["remote"]), "Unexpected pipe client")
    lane = obj("lane")
    require(lane == {"before": 1, "after": 0}, "Pending command not cleared")
    row, = csv.DictReader(read("timings.csv").splitlines())
    require(row["id"] == before["id"] and row["index"] == "0", "Unexpected SDK job")
    sdk, bridge = float(row["sdk_ms"]), float(row["bridge_ms"])
    if mode == "timeout":
        deadline = obj("deadline")
        require(deadline["outcome"] == "deadline exceeded" and
                deadline["sdk_ms"] == sdk and 179000 <= sdk <= 205000, "Missing GoProxy deadline")
        require(recovery["gap_ms"] == 0, "Unexpected reconnect")
    else:
        require(0 < recovery["gap_ms"] < bridge < sdk and not (folder/"deadline.json").exists(),
                "Unexpected restart timing")
    return dict(mode=mode, remote=ready["remote"], version=ready["version"],
                restarted=restart, proof=before, recovery=recovery, pending=lane,
                sdk_ms=sdk, sdk_result="deadline exceeded" if mode == "timeout" else "42",
                bridge_ms=bridge)


def pair(crash, timeout):
    a, b = verify(crash, "crash"), verify(timeout, "timeout")
    require(a["remote"] == b["remote"] and a["version"] == b["version"], "Mixed stands")
    require(a["proof"]["id"] != b["proof"]["id"], "Repeated operation ID")
    return [a, b]


if __name__ == "__main__":
    print(json.dumps(pair(*map(Path, sys.argv[1:])), indent=2))
