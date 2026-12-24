"""Assemble the x64 RDP kit from a matched pair and a Designer-verified EPF."""
import argparse
import hashlib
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
    pe = struct.unpack_from("<I", data, 60)[0]
    if data[:2] != b"MZ" or data[pe:pe+6] != b"PE\0\0\x64\x86":
        raise ValueError("Expected Windows x64 PE")


def package(pair, epf, dump, output):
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
    release = version + "-" + digest(proxy + dll + body)[:16]
    files = {"README.md": (HERE/"README.md").read_bytes(), "LICENSE": (ROOT/"LICENSE").read_bytes(),
             "Answer42-MIT.txt": (ROOT/"1c/MCPToolkit/licenses/Answer42-MIT.txt").read_bytes(),
             "VERSION.txt": (release + "\nEmbedded MCPHttpTransport.dll SHA256 " + digest(native) + "\n").encode()}
    template = (HERE/"Setup.ps1").read_text(encoding="utf-8")
    for side, payload in {"PC": {"toolkit-proxy.exe": proxy, "MCPRdpPlugin.dll": dll},
                          "Terminal": {epf.name: body}}.items():
        hashes = "@{" + ";".join(f"'{k}'='{digest(v)}'" for k, v in payload.items()) + "}"
        script = template.replace("@@SIDE@@", side).replace("@@RELEASE@@", release).replace("@@HASHES@@", hashes)
        files[side+"/Setup.ps1"] = script.replace("\n", "\r\n").encode("utf-8-sig")
        files.update({side+"/"+k: v for k, v in payload.items()})
    files["PC/config.example.json"] = (HERE/"config.example.json").read_bytes()
    files["PC/config.channels.example.json"] = (HERE/"config.channels.example.json").read_bytes()
    files["SHA256SUMS"] = "".join(f"{digest(data)}  {name}\n" for name,data in files.items()).encode()
    output.mkdir(parents=True, exist_ok=True)
    target = output / f"Toolkit-RDP-{release}-win-x64.zip"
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


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("pair", type=Path)
    parser.add_argument("epf", type=Path)
    parser.add_argument("dump", type=Path, help="Fresh Designer dump of this EPF")
    parser.add_argument("--out", type=Path, default=ROOT/"build")
    args = parser.parse_args()
    package(args.pair, args.epf, args.dump, args.out)
