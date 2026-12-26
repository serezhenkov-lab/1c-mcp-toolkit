"""Build the pinned, offline TASK-084 kit. No proxy, registration, credentials or 1C sessions."""
import argparse
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import uuid
import zipfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[2]
LOCAL = ROOT / ".local"
PLUGIN = ROOT / "native_components/MCPRdpPlugin"
EPF = LOCAL / "task084/epf-verified"
PROXY = LOCAL / "architecture-084/toolkit-proxy.exe"
FIXTURES = {
    "Toolkit.epf": (EPF / "MCPToolkit.epf", "d9d0a562281fcf71574fad83a2a85f43002a0257697dfd03c8827103fc0848e1"),
    "1Cv8.1CD": (LOCAL / "core-check/db83/1Cv8.1CD", "45b004dfb50c7f4c9ffcaa6d8ffab48d6230ca5fe26decf8564fc64625adb01a"),
    "StandUserCheck.epf": (LOCAL / "rdp066/StandUserCheck.epf", "34372d1c95d61f487f778747de0a57f4e23c84153cb806ccffd2b055cb2b6c69"),
}
PROXY_SHA = "31069120afdbb18932d024376145b356c85bb06a9beca44c01725aa41eab897f"
DLL_SHA = "cb3fc579282aa8d4a468ab8766e496d567508ed64d50d0432a5894e0092c656d"


def verify(path, digest):
    if path.resolve() != path or hashlib.sha256(path.read_bytes()).hexdigest() != digest:
        raise ValueError(f"Unexpected fixture: {path.name}")


def write(path, data):
    path.write_text(json.dumps(data, ensure_ascii=False, indent=2), encoding="utf-8")


def commands(run, early=False, coordinated=False):
    # Same unique mark and independent reader as TASK-067. Runs only on the per-trial file copy.
    code = (HERE / "counter.bsl").read_text(encoding="utf-8-sig").replace("@RUN@", run).strip()
    if coordinated:
        if early:
            raise ValueError("An early cut is independent of the coordinated interruption")
        barrier = (HERE / "cutoff.bsl").read_text(encoding="utf-8-sig").strip()
        code = code[:code.index("Конец084 =")] + barrier + "\n" + code[code.index("Ответ084 ="):]
    if early:
        # A separate no-write case. Never begin the transaction in this command.
        code = code[:code.index("НачатьТранзакцию();")] + code[code.index("Конец084 ="):]
    return {
        "execute_code_operation": dict(request_id=run, execution_context="server", wait_timeout_ms=0, code=code),
        "get_operation_by_request_id": dict(request_id=run),
        "execute_query": dict(request_id=run + "-read", query="ВЫБРАТЬ 84 КАК Контроль"),
    }


def launcher(terminal, mode, step, *, bench=False, script="terminal.ps1"):
    if step == "Confirm" and not bench:
        raise ValueError("Confirmation requires the independent measurement mode")
    name = mode if step == "Start" else mode + "-" + step.lower()
    extra = " -AllowTestClientStop" if mode in ("saved", "missing", "early") and step == "Start" else ""
    if bench:
        if mode != "idle" or step not in ("Start", "Confirm"):
            raise ValueError("Expected an independent idle run")
        name, extra = ("idle-bench" if step == "Start" else "idle-confirm"), " -BenchOnly"
    launch = ('@echo off\n'
              f'powershell.exe -NoProfile -File "%~dp0{script}" '
              f'-Case {mode} -Step {step} -AllowToolkitDrive{extra}\n'
              'if errorlevel 1 echo STOP. Inspect this case, do not submit a second request.\n'
              'pause\n')
    (terminal / (name + ".cmd")).write_text(launch, encoding="ascii", newline="\r\n")


def idle_confirmation(terminal):
    """Stage only the two extra files for a kit already running its original watcher."""
    script = "idle-confirm.ps1"
    if (terminal / script).exists() or (terminal / "idle-confirm.cmd").exists():
        raise FileExistsError("Expected an unused folder for the idle confirmation scripts")
    (terminal / script).write_text((HERE / "terminal.ps1").read_text(encoding="utf-8-sig"), encoding="utf-8-sig")
    launcher(terminal, "idle", "Confirm", bench=True, script=script)


def batch_launchers(terminal):
    for source, target in (("terminal.ps1", "worker084.ps1"), ("batch.ps1", "batch.ps1")):
        (terminal / target).write_text((HERE / source).read_text(encoding="utf-8-sig"), encoding="utf-8-sig")
    for name, action in (("batch", "Start"), ("batch-resume", "InspectResume"), ("batch-finish", "Finish")):
        text = ('@echo off\n'
                f'powershell.exe -NoProfile -File "%~dp0batch.ps1" -Action {action}\n'
                'if errorlevel 1 echo STOP. Inspect the batch logs before proceeding. Never duplicate an operation.\n'
                'pause\n')
        (terminal / (name + ".cmd")).write_text(text, encoding="ascii", newline="\r\n")


def stage(port, work, files, parallel=False, batch=False):
    pc, terminal = work / "PC", work / "Terminal"
    trials = {}
    modes = ("dialog", "saved", "missing", "early", "disk") if parallel else ("dialog", "saved", "missing")
    for mode in modes:
        key = uuid.uuid4().hex
        trials[mode] = dict(key=key, channel="test084-" + key[:12] + "-" + mode)
        coordinated = batch and mode in ("saved", "missing", "disk")
        payload = commands(key, mode == "early", coordinated)
        if mode == "disk":
            del payload["execute_query"]["request_id"]
        write(pc / f"{mode}.json", payload)
        if parallel:
            steps = ["Finish"] if batch and mode != "early" else ["Start", "Finish"]
            if mode in ("saved", "missing", "early"):
                steps.extend(["Inspect", "Resume"])
            for step in steps:
                launcher(terminal, mode, step)
    if batch:
        batch_launchers(terminal)
        launcher(terminal, "disk", "Inspect")
        shutil.copyfile(HERE / "cutoff.bsl", pc / "cutoff.bsl")
    elif parallel:
        launcher(terminal, "idle", "Start")
    if parallel:
        launcher(terminal, "idle", "Start", bench=True)
        launcher(terminal, "idle", "Confirm", bench=True)
    meta = dict(port=port, trials=trials, files=files)
    write(terminal / "manifest.json", meta)
    write(pc / "manifest.json", meta)
    channels = [trials["disk"]["channel"]] if parallel else []
    write(pc / "config.json", dict(port=port, channels=channels, auto_register=False, rdp_dvc=True,
          monitor=dict(enabled=True, use_password=True, allow_management=True,
                       channels={t["channel"]: {"connection": "rdp" if m == "disk" else "rdp_dvc"}
                                 for m, t in trials.items()})))
    shutil.copyfile(HERE / "audit.py", pc / "audit.py")
    (terminal / "terminal.ps1").write_text((HERE / "terminal.ps1").read_text(encoding="utf-8-sig"),
                                            encoding="utf-8-sig")
    for folder in (pc, terminal):
        lines = [f"{hashlib.sha256(p.read_bytes()).hexdigest()}  {p.name}" for p in sorted(folder.iterdir())]
        (folder / "SHA256SUMS").write_text("\n".join(lines) + "\n", encoding="ascii")


def prepare(port, parallel=False, batch=False):
    if batch and not parallel:
        raise ValueError("--batch requires --parallel and a dedicated T drive")
    if LOCAL.resolve() != LOCAL or not 1024 <= port <= 65535:
        raise ValueError("Expected local .local directory and an unused non-system port")
    if parallel:
        base = LOCAL / "parallel084"
        source = base / "Toolkit.epf"
        native = base / "src/MCPToolkit/Templates/MCPHttpTransport/Ext/Template.bin"
        require_pair(base / "bin", native)
        files = dict(FIXTURES)
        files["Toolkit.epf"] = (source, hashlib.sha256(source.read_bytes()).hexdigest())
        work = Path(tempfile.mkdtemp(dir=LOCAL, prefix="parallel-084-kit-"))
        print(work, flush=True)
        for part in ("PC", "Terminal"):
            (work / part).mkdir()
        for name, (src, digest) in files.items():
            verify(src, digest)
            shutil.copyfile(src, work / "Terminal" / name)
            verify(work / "Terminal" / name, digest)
        for name in ("toolkit-proxy.exe", "MCPRdpPlugin.dll"):
            shutil.copyfile(base / "bin" / name, work / "PC" / name)
        require_pair(work / "PC", native)
        stage(port, work, {k: v[1] for k, v in files.items()}, True, batch)
        return work
    verify(PROXY, PROXY_SHA)
    for path, digest in FIXTURES.values():
        verify(path, digest)
    dump = EPF / "roundtrip"
    verify(dump / "MCPToolkit/Templates/MCPHttpTransport/Ext/Template.bin", DLL_SHA)
    work = Path(tempfile.mkdtemp(dir=LOCAL, prefix="recovery-084-"))
    print(work, flush=True)
    build, pc, terminal = (work / name for name in ("pair", "PC", "Terminal"))
    for folder in (build, pc, terminal):
        folder.mkdir()
    for name, (src, digest) in FIXTURES.items():
        shutil.copyfile(src, terminal / name)
        verify(terminal / name, digest)
    shutil.copyfile(PROXY, build / PROXY.name)
    verify(build / PROXY.name, PROXY_SHA)
    # Actual mstsc pair, not the isolated plugin test pipe. The stock packer verifies PE,
    # embedded proxy hash, DLL compatibility, BSP version and every ZIP entry.
    subprocess.run([str(PLUGIN / "build.cmd"), str(build)], cwd=work, check=True)
    versioned = build / "MCPToolkit__26_D24_L50.epf"
    shutil.copyfile(terminal / "Toolkit.epf", versioned)
    subprocess.run([sys.executable, "-B", PLUGIN / "distribution/package.py", build, versioned,
                    dump, "--out", build], check=True)
    archive, = build.glob("*.zip")
    with zipfile.ZipFile(archive) as bundle:
        for name in ("Setup.ps1", "toolkit-proxy.exe", "MCPRdpPlugin.dll"):
            (pc / name).write_bytes(bundle.read("PC/" + name))
    verify(pc / PROXY.name, PROXY_SHA)
    stage(port, work, {k: v[1] for k, v in FIXTURES.items()})
    return work


def require_pair(pair, native):
    proxy = (pair / "toolkit-proxy.exe").read_bytes()
    plugin = (pair / "MCPRdpPlugin.dll").read_bytes()
    transport = native.read_bytes()
    if (hashlib.sha256(proxy).hexdigest().upper().encode() not in plugin
            or b"MCPD084" not in plugin or b"MCPD084" not in transport
            or b"1c-mcp-toolkit-dvc084-" not in proxy
            or "1c-mcp-toolkit-dvc084-".encode("utf-16le") not in plugin
            or "MCPToolkit-DVC084".encode("utf-16le") not in transport):
        raise ValueError("Expected matched MCPD084 test binaries")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--port", type=int, required=True)
    parser.add_argument("--parallel", action="store_true", help="Use dedicated MCPD084 pair with T drive launchers")
    parser.add_argument("--batch", action="store_true", help="Coordinate saved, missing, disk, dialog and idle via one WTS disconnect")
    args = parser.parse_args()
    prepare(args.port, args.parallel, args.batch)
