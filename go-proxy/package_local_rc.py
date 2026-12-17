"""Build the tested TASK-028 pair only. No installation or configuration."""

import hashlib
import zipfile
from pathlib import Path
from tempfile import NamedTemporaryFile

ROOT = Path(__file__).resolve().parents[1]
OUT = ROOT / "build"
RELEASE = "26.D17.L34"
EPF = f"MCPToolkit__{RELEASE.replace('.', '_')}.epf"
PROXY = ROOT / ".local/release-L34/toolkit-proxy.exe"
SOURCES = {
    EPF: OUT / EPF,
    "toolkit-proxy.exe": PROXY,
    "LOCAL-RC.md": ROOT / "go-proxy/LOCAL-RC.md",
    "check_rollback.py": ROOT / "go-proxy/check_rollback.py",
    "LICENSE": ROOT / "LICENSE",
}
PINNED = {
    EPF: "75c0f8ac2745c09689c594669ea112d6805a6806233ae35dacff191ac35686c0",
    "toolkit-proxy.exe": "845c7a645e08184f68617adadf095dcbf4c80ceeecf6faae04138dc2e0015a49",
}


def package():
    data = {name: path.read_bytes() for name, path in SOURCES.items()}
    hashes = {name: hashlib.sha256(body).hexdigest() for name, body in data.items()}
    if not PINNED.items() <= hashes.items():
        raise ValueError("Untested pair")
    data["SHA256SUMS"] = "".join(
        f"{digest}  {name}\n" for name, digest in hashes.items()
    ).encode()
    path = OUT / f"1C-MCP-Toolkit-Core-{RELEASE}-local-win-x64.zip"
    with NamedTemporaryFile(dir=OUT, delete=False) as handle:
        temp = Path(handle.name)
    try:
        with zipfile.ZipFile(temp, "w") as archive:
            for name, body in data.items():
                archive.writestr(zipfile.ZipInfo(name), body, zipfile.ZIP_DEFLATED)
        with zipfile.ZipFile(temp) as archive:
            if archive.namelist() != list(data) or any(
                archive.read(name) != body for name, body in data.items()
            ):
                raise ValueError("Archive mismatch")
        temp.replace(path)
    finally:
        temp.unlink(missing_ok=True)
    print(path, hashlib.sha256(path.read_bytes()).hexdigest())


if __name__ == "__main__":
    package()
