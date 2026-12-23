"""Report only complete, sequential TASK-059 runs. All durations in ms."""
import json
from pathlib import Path
from statistics import mean
import sqlite3
import sys


def check(ok, reason):
    if not ok:
        raise ValueError("Incomplete series: " + reason)


def client(rows, ids):
    check(len(rows) < 50000, "trace truncated")
    check(all(b["ms"] >= a["ms"] for a, b in zip(rows, rows[1:])), "clock moved backwards")
    check(not any(r["stage"].endswith("_error") for r in rows), "EPF error")
    for stage in ("request", "confirmed"):
        check([r["id"].lower() for r in rows if r["stage"] == stage] == ids, stage)
    starts = [i for i, r in enumerate(rows) if r["stage"] == "request"]
    for i, start in enumerate(starts):
        end = starts[i+1] if i+1 < len(starts) else len(rows)
        events = rows[start:end]
        check(sum(r["stage"] == "response_move" for r in events) == 1, "publication")
        stop = next(k for k, r in enumerate(events) if r["stage"] == "response_move")
        times = {r["stage"]: r["ms"] for r in events[:stop+1]}
        check(len(times) == stop+1, "duplicate stages")
        check([r["id"].lower() for r in events if r["stage"] == "delivery"][:1] == [ids[i]], "delivery")
        check(any(r["stage"] == "confirmed" for r in events), "missing acknowledgement")
        confirm = next(r["ms"] for r in events if r["stage"] == "confirmed")
        times["confirmed"] = confirm
        times["next_poll"] = next(r["ms"] for r in events[stop+1:] if r["stage"] == "poll")
        post = {}
        for event in events[stop+1:]:
            if event["stage"] == "poll":
                break
            post[event["stage"]] = event["ms"]
        extra = {}
        if {"probe_read", "probe_current", "presence_move"} <= post.keys():
            # Includes the short transition from publication to the paused signal.
            extra["response_to_paused"] = post["presence_move"] - times["response_move"]
            extra["paused_current"] = post["probe_current"] - post["probe_read"]
        for r in reversed(rows[:start]):
            if r["stage"] == "poll":
                times["poll"] = r["ms"]
                break
            times.setdefault(r["stage"], r["ms"])

        def diff(a, b):
            return times[b] - times[a]
        parts = "running fence_prepare fence_write fence_move presence_start probe_stat probe_read probe_current presence_prepare presence_write presence_move presence_end execute_start execute_end send serialized delivery hash ack_absent running_check fence_read write_start response_write response_check response_move confirmed".split()
        check(set(parts) <= times.keys(), "missing stage")
        yield dict(receive_ms=diff("receive","running"), core=diff("running","write_start"),
                   fence=diff("running","fence_move"), dispatch=diff("presence_end","execute_start"),
                   prepare=diff("execute_end","hash"), combined=diff("fence_move","presence_end"),
                   until_poll=diff("response_move","next_poll"), ack=diff("next_poll","confirmed"),
                   misc=diff("fence_move","presence_start")+diff("presence_end","execute_start")+diff("execute_end","hash"),
                   poll_before_receive=diff("poll","receive"),
                   request_read=diff("request_size","request"), recheck=diff("request","recheck"),
                   rename=diff("recheck","running"), publish=diff("write_start","response_move"),
                   busy=diff("presence_start","presence_end"), checks=diff("hash","write_start"),
                   **extra,
                   **{b: diff(a,b) for a,b in zip(parts,parts[1:])})


def report(folder):
    lines = [json.loads(s) for s in (folder / "results.jsonl").read_text(encoding="utf8").splitlines()]
    calls = [r for r in lines if r["step"] == "timing"]
    check([(r["pause"],r["index"]) for r in calls] == [(p,i) for p in (0,4) for i in range(20)], "calls")
    db = folder.resolve() / "journal/operations.sqlite3"
    con = sqlite3.connect(db.as_uri()+"?mode=ro", uri=True)
    try:
        ids = [r[0].lower() for r in con.execute(
            "SELECT id FROM file_dispatch WHERE tool='execute_query' AND state='finished' ORDER BY rowid")]
    finally:
        con.close()
    check(len(set(ids)) == len(ids) == 41, "GoProxy IDs")
    metrics = [{"sdk": c["sdk_ms"]} for c in calls]
    if json.loads((folder/"start.json").read_text())["load"] == "trace":
        trace = json.loads((folder/"trace.json").read_text(encoding="utf-8-sig"))
        for m, t in zip(metrics, list(client(trace["rows"], ids))[1:], strict=True):
            m.update(t)
    for i, c in enumerate(calls):
        files = c.get("files", {}).get(ids[i+1], {})
        for a,b in (("request.json","running"),("running","fence.json"),("running","response.json.tmp")):
            if a in files and b in files:
                metrics[i][a+"->"+b] = files[b]-files[a]
        if "core" in metrics[i] and "running->response.json.tmp" in metrics[i]:
            metrics[i]["boundary_gap"] = metrics[i]["running->response.json.tmp"]-metrics[i]["core"]
    return metrics


def summarize(metrics):
    for key in sorted(set().union(*metrics)):
        print(key, end=" ")
        for series in (metrics[:20],metrics[20:]):
            values = sorted(m[key] for m in series if key in m)
            print((values[9],values[18],mean(values)) if len(values)==20 else f"incomplete {len(values)}/20", end=" ")
        print()


if __name__ == "__main__":
    for arg in sys.argv[1:]:
        summarize(report(Path(arg)))
