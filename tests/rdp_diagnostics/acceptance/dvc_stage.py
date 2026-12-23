"""Instrument the terminal launcher only. Keep the unmodified Q21 EPF."""
import hashlib
import json
from pathlib import Path
import subprocess
import sys

here = Path(__file__).resolve().parent
repo = here.parents[2]
work = repo/".local/rdp066"
kit = repo/".local/rdp068/kit-Q21/Terminal"
epf, = kit.glob("MCPToolkit__*.epf")
subprocess.run([sys.executable, here.parent/"dvc/terminal/pack.py", epf], check=True)
script = work/"run.ps1"
ps = script.read_text(encoding="utf-8-sig")
memory = sys.argv[1:] == ["--memory"]
monitor = "" if memory else (here/"window.ps1").read_text()
ps = ps[:ps.index("if ($Transactions) { $verifyArguments")] + monitor + "\n" + ps[ps.index("$arguments = @(",ps.index("if ($Transactions) { $verifyArguments")):ps.index("if ($LocalTest) {")]
ps += r'''
$form=Start-Process -FilePath $exe -PassThru -ArgumentList $arguments
$window68.Start($form.Id,"$work\window68.csv")
Write-Output "Monitoring visible 1C PID $($form.Id). Leave both windows open."
$form.WaitForExit()
$window68.Finish()
if ($window68.error){ throw $window68.error }
Write-Output "Monitoring finished."
}
Start-StandCopy $channel ''
'''
if memory:
    ps = ps[:ps.index("$window68.Start")] + (here/"memory.ps1").read_text()
script.write_text(ps,encoding="utf-8-sig")
manifest = work/"manifest.json"
data = json.loads(manifest.read_text())
data["files"]["run.ps1"] = hashlib.sha256(script.read_bytes()).hexdigest()
manifest.write_text(json.dumps(data))
