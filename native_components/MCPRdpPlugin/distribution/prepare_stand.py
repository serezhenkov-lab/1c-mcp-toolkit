"""Build a private terminal stand only. Never include it in the distribution."""
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import sys
import zipfile

src = Path(__file__).resolve().parent
repo = src.parents[2]
work = repo / ".local/rdp068"
base = repo / ".local/rdp066"
diag = repo / "tests/rdp_diagnostics/dvc/terminal"
kit = work / "kit-Q21/Terminal"
epf, = kit.glob("MCPToolkit__*.epf")
subprocess.run([sys.executable, diag/"pack.py", epf], check=True)
stage = work / "stage"
stage.mkdir(exist_ok=True)
manifest = json.loads((base/"manifest.json").read_text())
for name in ("StandUserCheck.epf","1Cv8.1CD","Toolkit.epf"):
    shutil.copyfile(base/name,stage/name)
with zipfile.ZipFile(stage/"versions.zip","w",zipfile.ZIP_DEFLATED) as z:
    for ver in ("Q06","Q21"):
        for path in (work/f"kit-{ver}/Terminal").iterdir():
            if path.name == "Setup.ps1" or path.suffix==".epf":
                z.write(path,f"{ver}/Terminal/{path.name}")
    z.write(src/"Test-Setup.ps1","Test-Setup.ps1")
head = (base/"run.ps1").read_text(encoding="utf-8-sig")
head = head[:head.index("if ($Transactions) { $verifyArguments")]
head += r'''
$versions=Join-Path $work 'versions'
if ((Get-FileHash "$root\versions.zip").Hash -ne $manifest.files.'versions.zip') {throw 'Kit mismatch'}
Expand-Archive -LiteralPath "$root\versions.zip" -DestinationPath $versions
& "$versions\Test-Setup.ps1" -Previous "$versions\Q06" -Current "$versions\Q21" -Side Terminal -KeepCurrent
$setup="$versions\Q21\Terminal\Setup.ps1"
$installed=& $setup Status -Stand
$epf=Get-ChildItem -LiteralPath $installed.Directory -Filter '*.epf'
if (!$installed.Installed -or (Get-FileHash -LiteralPath $epf.FullName).Hash -ne $manifest.files.'Toolkit.epf') {throw 'EPF mismatch'}
$arguments = @('ENTERPRISE','/F',('"' + $work + '"'),'/N','MVPTester','/Execute',('"' + $epf.FullName + '"'),
    '/C',('"startup;mode=dvc;channel=' + $channel + '"'),
    '/DisableStartupDialogs','/DisableStartupMessages','/Out',('"' + $work + '\form.log"'))
$form=Start-Process -FilePath $exe -PassThru -ArgumentList $arguments
Write-Output "Installed EPF started PID $($form.Id). Wait for the host check, then close this 1C."
$form.WaitForExit()
$removed=& $setup Remove -Stand
if ($removed.Installed -or (Test-Path -LiteralPath $installed.Directory)) {throw 'Terminal removal failed'}
Write-Output 'Terminal removed'
}
Start-StandCopy $channel ''
'''
(stage/"run.ps1").write_text(head,encoding="utf-8-sig")
for name in ("run.ps1","versions.zip"):
    manifest["files"][name] = hashlib.sha256((stage/name).read_bytes()).hexdigest()
(stage/"manifest.json").write_text(json.dumps(manifest))
script = (base/"stage.ps1").read_text().replace("'run.ps1','Toolkit.epf'","'versions.zip','run.ps1','Toolkit.epf'")
(stage/"stage.ps1").write_text(script)
