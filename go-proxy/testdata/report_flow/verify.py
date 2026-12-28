"""Run with a prebuilt Go test binary. All data is synthetic and local."""
import hashlib
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import time


def sha(data):
    return hashlib.sha256(data).hexdigest()


def run(executable, monitor):
    env = dict(os.environ, TOOLKIT_REPORT_RECIPE="1", TOOLKIT_REPORT_MONITOR=str(int(monitor)))
    cmd = [str(executable), "-test.run=^TestReportRecipe$", "-test.timeout=60s"]
    with subprocess.Popen(cmd, env=env, text=True, encoding="utf-8",
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE) as child:
        def step(**request):
            child.stdin.write(json.dumps(request) + "\n")
            child.stdin.flush()
            for line in child.stdout:
                if line.startswith("RECIPE "):
                    return json.loads(line[7:])
            raise RuntimeError("fixture ended before reply")

        def call(name, **args):
            out = step(name="rdp_" + name, arguments=args)["structuredContent"]["result"]
            if not out.get("success"):
                raise ValueError(out.get("error"))
            return out

        def operation(name, **args):
            status = call("status")
            sid = status["sessions"][0]["session"]
            request = dict(session=sid, request_id=status["next_request_id"], **args)
            call(name, **request)
            for _ in range(60):
                out = call("task_status", session=sid, request_id=request["request_id"])
                if out["state"] == "succeeded":
                    return out, request
                if out["state"] not in ("starting", "running"):
                    raise RuntimeError(out["state"])
                time.sleep(.05)
            raise TimeoutError(name)

        before = step()
        name = "audit_" + secrets.token_hex(8)
        data = b"info,1\nwarn,2\ninfo,3\ninfo,4\n"
        fields = [
            dict(name="kind", role="level", type="enum", choices=["info", "warn"]),
            dict(name="take", role="limit", type="integer", min=1, max=4, default=1),
            dict(name="summary", role="summary", type="boolean", default=False),
        ]
        definition = dict(task=name, version="3.2", action="filter_csv_v1", fields=fields,
                          result="csv", input="fixture.csv", sha256=sha(data))
        step(fixture="owner", definition=definition)
        sid = call("status")["sessions"][0]["session"]
        [descriptor] = call("list_tasks", session=sid)["data"]
        if descriptor["task"] != name or descriptor["fields"] != fields:
            raise ValueError("published fields")
        sent, _ = operation("upload", source="fixture.csv", target="fixture.csv")
        if sent["sha256"] != sha(data):
            raise ValueError("upload digest")
        report, request = operation("run_task", task=name, version=descriptor["version"],
                                    parameters={"kind": "warn", "summary": True})
        step(fixture="reconnect")
        request["session"] = call("status")["sessions"][0]["session"]
        replay = call("run_task", **request)
        if replay["scenario"] != report["scenario"] or replay["scenario"]["runs"] != 1:
            raise ValueError("replay")
        received, _ = operation("download", source=report["file"], target="result.csv")
        if step() != before:
            raise ValueError("catalog schema changed")
        expected = "warn,2\n# rows=1 complete=true\n"
        if step(fixture="check") != expected or received["sha256"] != sha(expected.encode()):
            raise ValueError("unexpected output")
        if child.wait(timeout=10):
            raise RuntimeError("fixture failed")
        print("monitor", monitor, "schemas", sha(json.dumps(before, sort_keys=True).encode()),
              "CSV", received["sha256"], "runs", replay["scenario"]["runs"])


if __name__ == "__main__":
    for enabled in (False, True):
        run(Path(sys.argv[1]).resolve(strict=True), enabled)
