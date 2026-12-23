"""Package the real EPF with the existing isolated stand and its user check."""
import argparse
import hashlib
import json
from pathlib import Path
import secrets
import shutil
import re

src = Path(__file__).resolve().parent
root = src.parents[3] / ".local/rdp066"
parser = argparse.ArgumentParser()
parser.add_argument("epf", type=Path, help="versioned EPF from build/")
args = parser.parse_args()
module = src.parents[3] / "1c/MCPToolkit/MCPToolkit/Ext/ObjectModule.bsl"
version, = re.findall(r'Сведения\.Вставить\("Версия", "([^"]+)"\)', module.read_text(encoding="utf-8"))
if args.epf.name != "MCPToolkit__" + version.replace(".", "_") + ".epf":
    parser.error("Use a freshly built EPF matching the registration version")
shutil.copyfile(args.epf, root / "Toolkit.epf")
original = (src.parents[1] / "client.ps1").read_text(encoding="utf-8-sig")
check = original[original.index("$work = Join-Path"):original.index("function Write-StandSnapshot")]
check = check.replace(",'Legacy.epf'", "")
run = (src / "run.ps1").read_text(encoding="utf-8").replace("# PREFLIGHT", check)
(root / "run.ps1").write_text(run, encoding="utf-8-sig")
shutil.copyfile(src / "stage.ps1", root / "stage.ps1")
files = {name: hashlib.sha256((root / name).read_bytes()).hexdigest()
         for name in ("run.ps1", "Toolkit.epf", "StandUserCheck.epf", "1Cv8.1CD")}
channel = "test066-" + secrets.token_hex(4)
(root / "manifest.json").write_text(json.dumps(dict(files=files, channel=channel, version=version)))
print(channel)
