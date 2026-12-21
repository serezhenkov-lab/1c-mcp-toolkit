"""Six isolated runs with one client launcher. Never replay a failed command."""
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


def prepare():
    manifest = read(ROOT / "manifest.json")
    files = manifest["files"]
    require(manifest.get("check_clock_request") and
            {"baseline.exe", "Baseline.epf", "probe-proxy.exe", "Probe.epf"} <= files.keys(),
            "Full kit with clock checks, baseline and deadline probe required")
    for name, expected in files.items():
        require(Path(name).name == name and name not in (".", ".."), "Invalid file name")
        require(hashlib.sha256((ROOT / name).read_bytes()).hexdigest() == expected, "Bad hash " + name)
    require(not (ROOT / "start.json").exists(), "Use a fresh kit")
    runs = ROOT / "runs"
    runs.mkdir()
    for index in range(1, len(CASES) + 1):
        case = runs / str(index)
        case.mkdir()
        for name in (*files, "manifest.json"):
            shutil.copyfile(ROOT / name, case / name)
    return runs


def main(local, first=1):
    runs = prepare()
    client = None
    summary = {"local": local, "first": first, "passed": [], "state": "running"}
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
        for index, (name, flags) in enumerate(CASES[first - 1:], first):
            case = runs / str(index)
            print(f"[{index}/{len(CASES)}] {name}", flush=True)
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
        print(f"suite_pass {len(summary['passed'])}/6, first={first}", flush=True)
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
    args = parser.parse_args()
    main(args.local_test, args.first)
