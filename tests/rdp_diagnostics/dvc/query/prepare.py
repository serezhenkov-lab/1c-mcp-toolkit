"""Generate an isolated test build; never modify the shipping DLL or EPF."""
from pathlib import Path
import json
import hashlib
import secrets
import shutil
import sys

src = Path(__file__).resolve().parent
repo = src.parents[3]
root = repo / ".local" / "rdp061query"
base = repo / ".local/rdp060p02"


def replace(path, begin, end, text):
    s = path.read_text(encoding="utf-8")
    if s.count(begin) != 1:
        raise ValueError(begin)
    a = s.index(begin)
    b = s.index(end, a) if end else a
    path.write_text(s[:a] + text + s[b:], encoding="utf-8")


def digest(p):
    return hashlib.sha256(p.read_bytes()).hexdigest()


def prepare():
    root.mkdir()
    files = json.loads((base / "manifest.json").read_text(encoding="utf-8-sig"))["files"]
    for name in ["1Cv8.1CD", "proxy.exe", "StandUserCheck.epf"]:
        if digest(base / name) != files[name]:
            raise ValueError(name)
        shutil.copyfile(base / name, root / name)
    (root / "designer").mkdir()
    shutil.copyfile(root / "1Cv8.1CD", root / "designer/1Cv8.1CD")
    shutil.copytree(repo / "1c/MCPToolkit", root / "epf")
    comp = root / "MCPHttpTransport"
    shutil.copytree(repo / "native_components/MCPHttpTransport", comp)
    shutil.copytree(repo / "native_components/QueryLineageAnalyzer/include/nlohmann",
                    root / "QueryLineageAnalyzer/include/nlohmann")
    pipe = r"\\.\pipe\MCPQ61-" + secrets.token_hex(16)
    hello = secrets.token_hex(24)
    (root / "pair.json").write_text(json.dumps(dict(pipe=pipe,hello=hello)))
    (comp / "src/pair.h").write_text(
        'constexpr wchar_t testPipe[]=LR"(' + pipe + ')";\n'
        'constexpr char hello61[]="' + hello + '";\n')
    refresh()
    with (comp / "CMakeLists.txt").open("a") as f:
        f.write("\ntarget_compile_options(MCPHttpTransport PRIVATE /utf-8)\n")


def refresh():
    comp = root / "MCPHttpTransport"
    shutil.copyfile(src / "endpoint.h", comp / "src/endpoint.h")
    shutil.copyfile(src / "inflight.h", comp / "src/inflight.h")
    cpp = comp / "src/http_transport.cpp"
    shutil.copyfile(repo / "native_components/MCPHttpTransport/src/http_transport.cpp", cpp)
    replace(cpp, "namespace mcp {", None, '#include "endpoint.h"\n#include "inflight.h"\n')
    replace(cpp, "    // Can only send response from PENDING state", None,
            '    if (!dvc61::holdResult(status_code,body)) return false;\n')
    replace(cpp, "    server_ = std::make_unique<httplib::Server>();", "\n}\n\nbool HttpTransport::Stop()",
            (src / "start.inc").read_text(encoding="utf-8"))
    module = root/"epf/MCPToolkit/Forms/Форма/Ext/Form/Module.bsl"
    marker = "\t\tРезультатЗапроса = Запрос.Выполнить();\n\n\t\t// Формирование схемы если запрошено"
    begin = "\t\t// Только диагностическая копия обработки в одноразовой файловой базе."
    old = begin in module.read_text(encoding="utf-8")
    replace(module,begin if old else marker,marker if old else None,(src/"count.inc").read_text(encoding="utf-8")+"\n")


def pack():
    files = {name:digest(root / name) for name in ("1Cv8.1CD","Toolkit.epf","StandUserCheck.epf","proxy.exe")}
    (root / "manifest.json").write_text(json.dumps({"files":files}))
    original = (src.parents[1] / "client.ps1").read_text(encoding="utf-8-sig")
    preflight = original[:original.index("function Write-StandSnapshot")]
    preflight = preflight.replace("param([switch]$LocalTest)", "param([switch]$LocalTest,[switch]$DisconnectOnce,[switch]$DiskTest)")
    preflight = preflight.replace(",'Legacy.epf'", "")
    # Reconnecting to a waiting host must not reuse the previous terminal database.
    preflight = preflight.replace("$work = Join-Path $env:TEMP ('ToolkitRdp-' + $run.id)",
        "$attempt = [guid]::NewGuid()\n$work = Join-Path $env:TEMP ('ToolkitRdp-' + $attempt.ToString('N'))")
    preflight = preflight.replace("([guid]$run.id).ToString('D')", "$attempt.ToString('D')")
    if "$attempt.ToString('N')" not in preflight or "$attempt.ToString('D')" not in preflight:
        raise ValueError("StandUserCheck needs the same GUID in the directory and /C")
    (root / "client.ps1").write_text(preflight + (src / "launch.ps1").read_text(encoding="utf-8"),encoding="utf-8-sig")
    shutil.copyfile(src/"split.ps1",root/"split.ps1")
    shutil.copyfile(src/"disk.ps1",root/"disk.ps1")


if __name__ == "__main__":
    {"prepare":prepare,"refresh":refresh,"pack":pack}[sys.argv[1]]()
