"""Isolated scenarios with one client launcher. Never replay a failed command."""
import argparse
import hashlib
import shutil
import subprocess
import sys
import time
from pathlib import Path

from host import ROOT, read, require, write

CASES = (
    ("signals", []),
    ("load_before", ["--load", "before"]),
    ("load_after", ["--load", "after"]),
    ("deadline", ["--deadline"]),
    ("interrupt_before", ["--interrupt", "before"]),
    ("interrupt_after", ["--interrupt", "after"]),
)


TIMINGS = (("trace", ["--load", "trace"]), ("control", ["--load", "control"]))
PAIRED = (("reference", ["--load", "trace"]), ("candidate", ["--load", "trace"]))


def prepare(cases=CASES):
    manifest = read(ROOT / "manifest.json")
    files = manifest["files"]
    if cases in (TIMINGS, PAIRED):
        require("Trace.epf" in files, "Build with --trace")
    else:
        require(manifest.get("check_clock_request") and
                {"baseline.exe", "Baseline.epf", "probe-proxy.exe", "Probe.epf"} <= files.keys(),
                "Full kit with clock checks, baseline and deadline probe required")
    for name, expected in files.items():
        require(Path(name).name == name and name not in (".", ".."), "Invalid file name")
        require(hashlib.sha256((ROOT / name).read_bytes()).hexdigest() == expected, "Bad hash " + name)
    require(not (ROOT / "start.json").exists(), "Use a fresh kit")
    runs = ROOT / "runs"
    runs.mkdir()
    for index in range(1, len(cases) + 1):
        case = runs / str(index)
        case.mkdir()
        for name in (*files, "manifest.json"):
            shutil.copyfile(ROOT / name, case / name)
        if cases == PAIRED and index == 1:
            shutil.copyfile(case / "Reference.epf", case / "Trace.epf")
            baseline = read(case / "manifest.json")
            baseline["files"]["Trace.epf"] = files["Reference.epf"]
            write(case / "manifest.json", baseline)
    return runs


def main(local, first=1, timings=False, wait_client=0):
    require(not timings or first == 1, "Timing series starts at 1")
    cases = TIMINGS if timings else CASES
    if timings and "Reference.epf" in read(ROOT / "manifest.json")["files"]:
        cases = PAIRED
    runs = prepare(cases)
    client = None
    summary = {"local": local, "first": first, "total": len(cases), "passed": [], "state": "running"}
    report = runs / "summary.json"
    write(report, summary)
    try:
        if local:
            with (runs / "client.log").open("wb") as log:
                client = subprocess.Popen(["pwsh.exe", "-NoProfile", "-File", ROOT / "suite.ps1", "-LocalTest"],
                                          stdout=log, stderr=subprocess.STDOUT,
                                          creationflags=subprocess.CREATE_NO_WINDOW)
        else:
            print("Start suite.ps1 once on RDP from the redirected kit folder.", flush=True)
            if wait_client:
                limit = time.monotonic() + wait_client
                while not (runs / "client.lock").is_file():
                    require(time.monotonic() < limit, "Waiting for suite.ps1 timed out")
                    time.sleep(.5)
        for index, (name, flags) in enumerate(cases[first - 1:], first):
            case = runs / str(index)
            print(f"[{index}/{len(cases)}] {name}", flush=True)
            summary["current"] = name
            write(report, summary)
            command = [sys.executable, "-u", "host.py", "--suite-client", *flags]
            if local:
                command.append("--local-test")
            try:
                subprocess.run(command, cwd=case, check=True)
            finally:
                (case / "stop").touch()
            end = time.monotonic() + 60
            while not (case / "client.done").exists():
                require(not (case / "client.failed").exists(), "Client failed")
                require(time.monotonic() < end, "Client did not confirm shutdown")
                time.sleep(.5)
            require((case / "client.done").read_text("ascii") == read(case / "start.json")["id"],
                    "Wrong client acknowledgement")
            summary["passed"].append(name)
        if client:
            require(client.wait(30) == 0, "Local client failed")
        summary["state"] = "passed"
        print(f"suite_pass {len(summary['passed'])}/{len(cases)}, first={first}", flush=True)
    finally:
        if summary["state"] != "passed":
            summary["state"] = "failed"
        (runs / "stop").touch()
        write(report, summary)
        if client and client.poll() is None:
            client.wait(45)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--local-test", action="store_true")
    parser.add_argument("--first", type=int, default=1, choices=(1, 4, 5, 6),
                        help="run only the remaining scenarios in a fresh kit")
    parser.add_argument("--timings", action="store_true")
    parser.add_argument("--wait-client", type=int, default=0, help="seconds to wait for the RDP launcher before starting the first proxy")
    args = parser.parse_args()
    main(args.local_test, args.first, args.timings, args.wait_client)
