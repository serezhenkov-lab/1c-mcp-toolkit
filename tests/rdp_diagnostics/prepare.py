"""Make one disposable Windows stand, without changing an installed proxy."""
import argparse
import hashlib
import json
from pathlib import Path
import shutil

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("version", help="e.g. 26.D20.U19")
    parser.add_argument("output", type=Path)
    parser.add_argument("--proxy-version", help="GoProxy build, defaults to the EPF version")
    parser.add_argument("--test-proxy", type=Path, help="stand-only GoProxy executable")
    parser.add_argument("--check-clock-request", action="store_true", help="require request_clock_probe")
    parser.add_argument("--user-check", type=Path, default=ROOT / "build/StandUserCheck.epf")
    parser.add_argument("--probe", type=Path, help="directory with the separate 60 s test proxy and Probe.epf")
    parser.add_argument("--trace", type=Path, help="TASK-059 instrumented EPF")
    parser.add_argument("--reference-trace", type=Path, help="instrumented baseline for paired timings")
    parser.add_argument("--baseline", type=Path, help="proxy before TASK-038, paired with Q22")
    args = parser.parse_args()
    version = args.version.replace(".", "_")
    proxy = args.proxy_version or args.version
    files = {
        "Toolkit.epf": ROOT / "build" / f"MCPToolkit__{version}.epf",
        "Legacy.epf": ROOT / "build" / "MCPToolkit__26_D20_T41.epf",
        "proxy.exe": args.test_proxy or ROOT / "build" / f"toolkit-proxy__{proxy.replace('.', '_')}.exe",
        "1Cv8.1CD": ROOT / ".local/core-check/db83/1Cv8.1CD",
        "host.py": HERE / "host.py",
        "suite.py": HERE / "suite.py",
        "suite.ps1": HERE / "suite.ps1",
        "client.ps1": HERE / "client.ps1",
        "StandUserCheck.epf": args.user_check,
        "README.md": HERE / "README.md",
    }
    if args.trace:
        files["Trace.epf"] = args.trace
    if args.reference_trace:
        if not args.trace:
            parser.error("--reference-trace requires --trace")
        files["Reference.epf"] = args.reference_trace
    if args.probe:
        files["Probe.epf"] = args.probe / "Probe.epf"
        files["probe-proxy.exe"] = args.probe / "probe-proxy.exe"
    if args.baseline:
        files["Baseline.epf"] = ROOT / "build/MCPToolkit__26_D20_Q22.epf"
        files["baseline.exe"] = args.baseline
    for source in files.values():
        if not source.is_file():
            raise FileNotFoundError(source)
    args.output.mkdir(parents=True, exist_ok=False)
    hashes = {}
    for name, source in files.items():
        dest = args.output / name
        shutil.copyfile(source, dest)
        if name == "client.ps1":
            # Keep the script readable by Windows PowerShell 5.1.
            dest.write_bytes(source.read_bytes().decode("utf-8-sig").encode("utf-8-sig"))
        hashes[name] = hashlib.sha256(dest.read_bytes()).hexdigest()
    (args.output / "manifest.json").write_text(
        json.dumps({"version": args.version, "proxy_version": proxy,
                    "check_clock_request": args.check_clock_request, "files": hashes}, indent=2), encoding="utf-8"
    )


if __name__ == "__main__":
    main()
