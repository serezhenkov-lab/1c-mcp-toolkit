"""Assemble the x64 RDP kit from a matched pair and a Designer-verified EPF."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import struct
import zipfile
from tempfile import NamedTemporaryFile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[2]


def digest(data):
    return hashlib.sha256(data).hexdigest()


def x64(data):
    if len(data) < 64 or data[:2] != b"MZ":
        raise ValueError("Expected Windows x64 PE")
    pe = struct.unpack_from("<I", data, 60)[0]
    if pe < 64 or data[pe:pe+6] != b"PE\0\0\x64\x86":
        raise ValueError("Expected Windows x64 PE")


def check_agent_kit(proxy, dll, agent, dev=False):
    """Reject mixed roles and old transports without executing package input."""
    x64(agent)
    for data, role in ((proxy, b"toolkit-proxy"), (agent, b"toolkit-proxy/cmd/toolkit-agent")):
        if b"path\t" + role + b"\n" not in data or b"1c-toolkit/agent-1" not in data:
            raise ValueError("Expected matching GoProxy and terminal agent builds")
    channel, pipe = (b"MCPDEV1", "dev1") if dev else (b"MCPDVC1", "dvc1")
    if (b"MCPI\x02\x00\x00\x00" not in proxy or channel not in dll
            or b"BCryptGenRandom\0" not in dll
            or f"1c-mcp-toolkit-{pipe}-".encode("utf-16le") not in dll
            or "-stand".encode("utf-16le") in dll or "-native-".encode("utf-16le") in dll):
        raise ValueError("Expected the release plugin with connection tags")


def package(pair, epf, dump, output, agent=None, dev=False):
    version, = re.findall(r'Сведения\.Вставить\("Версия", "(\d{2}\.[A-Z]\d{2}\.[A-Z]\d{2})"\)',
                          (dump/"MCPToolkit/Ext/ObjectModule.bsl").read_text(encoding="utf-8-sig"))
    if epf.name != "MCPToolkit__" + version.replace(".", "_") + ".epf":
        raise ValueError("EPF registration version mismatch")
    proxy = (pair/"toolkit-proxy.exe").read_bytes()
    dll = (pair/"MCPRdpPlugin.dll").read_bytes()
    native = (dump/"MCPToolkit/Templates/MCPHttpTransport/Ext/Template.bin").read_bytes()
    for data in (proxy, dll, native):
        x64(data)
    # Check the Designer export, including builds that reused a stale DLL.
    # The NUL distinguishes the one-shot API from BCryptHashData.
    if b"BCryptHash\x00" in native:
        raise ValueError("Terminal DLL requires BCryptHash (Windows Server 2016+)")
    if digest(proxy).upper().encode() not in dll:
        raise ValueError("Plugin was not built for this proxy")
    body = epf.read_bytes()
    payloads = {"PC": {"toolkit-proxy.exe": proxy, "MCPRdpPlugin.dll": dll},
                "Terminal": {epf.name: body}}
    binary = b""
    if agent is not None:
        binary = agent.read_bytes()
        check_agent_kit(proxy, dll, binary, dev)
        payloads["Agent"] = {"toolkit-agent.exe": binary}
    if dev:
        if (not binary or b"1c-mcp-toolkit-dev1-" not in proxy
                or b"1C-MCP-Toolkit-RDP-Agent-Dev" not in binary
                or "MCPToolkit-DEV1".encode("utf-16le") not in native
                or any(b"MCPDEV1" not in data or b"MCPDVC1" in data
                       for data in (proxy, dll, binary, native))):
            raise ValueError("Expected dev proxy, plugin, agent and EPF transport")
    elif any(b"MCPDEV1" in data for data in (proxy, dll, binary, native)):
        raise ValueError("Dev artifacts cannot be packaged as standard")
    release = version + "-" + digest(proxy + dll + body + binary)[:16]
    manifest = json.dumps({
        "format": 1, "platform": "windows-amd64", "release": release, "epf_version": version,
        "embedded_transport_sha256": digest(native),
        "rdp_environment": "dev" if dev else "standard",
        "agent_protocol": "1c-toolkit/agent-1" if binary else None,
        "sha256": {f"{side}/{k}": digest(v) for side, payload in payloads.items() for k, v in payload.items()},
    }, indent=2, sort_keys=True).encode() + b"\n"
    files = {"README.md": (HERE/"README.md").read_bytes(), "LICENSE": (ROOT/"LICENSE").read_bytes(),
             "manifest.json": manifest,
             "Answer42-MIT.txt": (ROOT/"1c/MCPToolkit/licenses/Answer42-MIT.txt").read_bytes(),
             "VERSION.txt": (release + "\nEmbedded MCPHttpTransport.dll SHA256 " + digest(native) + "\n").encode()}
    template = (HERE/"Setup.ps1").read_text(encoding="utf-8")
    if binary:
        files["RDP_AGENT.md"] = (ROOT/"go-proxy/RDP_AGENT.md").read_bytes()
        files["RDP_MONITOR.md"] = (ROOT/"go-proxy/RDP_MONITOR.md").read_bytes()
    for side, payload in payloads.items():
        hashes = "@{" + ";".join(f"'{k}'='{digest(v)}'" for k, v in payload.items()) + "}"
        script = template.replace("@@SIDE@@", side).replace("@@RELEASE@@", release).replace("@@HASHES@@", hashes)
        script = script.replace("@@ENVIRONMENT@@", "dev" if dev else "standard")
        script = script.replace("@@MANIFEST@@", digest(manifest)).replace("@@AGENT@@", digest(binary) if binary else "")
        files[side+"/Setup.ps1"] = script.replace("\n", "\r\n").encode("utf-8-sig")
        files.update({side+"/"+k: v for k, v in payload.items()})
    if dev:
        files["PC/config.example.json"] = (HERE/"config.dev.example.json").read_bytes()
        files["README.md"] = (HERE/"DEV.md").read_bytes()
    else:
        files["PC/config.example.json"] = (HERE/"config.example.json").read_bytes()
        files["PC/config.channels.example.json"] = (HERE/"config.channels.example.json").read_bytes()
    files["SHA256SUMS"] = "".join(f"{digest(data)}  {name}\n" for name,data in files.items()).encode()
    output.mkdir(parents=True, exist_ok=True)
    prefix = "Toolkit-RDP-Dev" if dev else "Toolkit-RDP"
    target = output / f"{prefix}-{release}-win-x64.zip"
    with NamedTemporaryFile(dir=output, delete=False) as handle:
        temp = Path(handle.name)
    try:
        with zipfile.ZipFile(temp, "w") as archive:
            for name, data in files.items():
                archive.writestr(zipfile.ZipInfo(name), data, zipfile.ZIP_DEFLATED)
        with zipfile.ZipFile(temp) as archive:
            if archive.namelist() != list(files) or any(archive.read(k) != v for k,v in files.items()):
                raise ValueError("Archive verification failed")
        temp.replace(target)
    finally:
        temp.unlink(missing_ok=True)
    target.with_suffix(".zip.sha256").write_text(f"{digest(target.read_bytes())}  {target.name}\n", encoding="ascii")
    print(target)
    return target


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("pair", type=Path)
    parser.add_argument("epf", type=Path)
    parser.add_argument("dump", type=Path, help="Fresh Designer dump of this EPF")
    parser.add_argument("--out", type=Path, default=ROOT/"build")
    parser.add_argument("--agent", type=Path, help="Optional Windows x64 toolkit-agent.exe")
    parser.add_argument("--dev", action="store_true", help="Require the isolated MCPDEV1 kit")
    args = parser.parse_args()
    package(args.pair, args.epf, args.dump, args.out, args.agent, args.dev)
