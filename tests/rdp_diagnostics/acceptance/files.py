"""Assemble the historical L56 and P02 diagnostic builds for identical SDK calls."""
import hashlib
import json
from pathlib import Path
import shutil
import sys

here = Path(__file__).resolve().parent
src = here.parent
local = here.parents[2]/".local"
out = local/sys.argv[1]
if out.parent != local or not out.name.startswith("bench68"):
    raise ValueError("Fresh bench68 folder required")
out.mkdir()
files = {}
for kit, names in [("rdp060p02b", {"proxy.exe":"proxy.exe", "Toolkit.epf":"Toolkit.epf", "Legacy.epf":"Legacy.epf",
    "1Cv8.1CD":"1Cv8.1CD", "StandUserCheck.epf":"StandUserCheck.epf", "Trace.epf":"Trace.epf"}),
    ("rdp059", {"Trace.epf":"Reference.epf","proxy.exe":"reference.exe"})]:
    base=local/kit
    manifest=json.loads((base/"manifest.json").read_text(encoding="utf-8-sig"))
    for name,target in names.items():
        data=(base/name).read_bytes()
        if hashlib.sha256(data).hexdigest()!=manifest["files"][name]:
            raise ValueError(name)
        (out/target).write_bytes(data)
suite=(src/"suite.py").read_text()
suite=suite.replace('baseline = read(case / "manifest.json")','''shutil.copyfile(case / "reference.exe", case / "proxy.exe")
            baseline = read(case / "manifest.json")
            baseline["files"]["proxy.exe"] = files["reference.exe"]
            baseline["proxy_version"] = "26.D21.L56"''')
(out/"suite.py").write_text(suite)
shutil.copyfile(src/"suite.ps1",out/"suite.ps1")
shutil.copyfile(here/"series.py",out/"series.py")
host=(src/"host.py").read_text(encoding="utf-8")
host=host[:host.index("async def measure_load")] + '''
async def measure_load(call, processes, variant):
    from series import series
    port = read(ROOT/"config.json")["port"]
    async with streamablehttp_client(f"http://127.0.0.1:{port}/mcp?channel=100") as (reader,writer,_):
        async with ClientSession(reader,writer) as client:
            await client.initialize()
            await series(client, record, check_admission=read(ROOT/"start.json")["local"])
    await wait_for(lambda: (ROOT/"trace.json").exists(),90,processes)
    await wait_for(receipts_complete,90,processes)


''' + host[host.index("async def run(local"):]
(out/"host.py").write_text(host,encoding="utf-8")
ps=(src/"client.ps1").read_text(encoding="utf-8-sig")
ps=ps.replace("Start-Process -FilePath $exe -WindowStyle Hidden -PassThru -ArgumentList $arguments\n}",
              "Start-Process -FilePath $exe -PassThru -ArgumentList $arguments\n}")
ps=ps.replace("$children = @()", (here/"window.ps1").read_text()+"\n$children = @()")
ps=ps.replace("    Write-StandSnapshot 'ready'",'''    $window68.Start($children[0].Id,"$work\\window.csv")
    Write-StandSnapshot 'ready' ''').replace("    Write-StandSnapshot 'ready'  ","    Write-StandSnapshot 'ready' ")
ps=ps.replace("    foreach ($child in $children) {\n        if (!$child.HasExited)",'''    try {
        $window68.Finish()
        if ($window68.error) {throw $window68.error}
        Copy-Item -LiteralPath "$work\\window.csv" -Destination "$root\\window.csv"
    } finally {
    foreach ($child in $children) {
        if (!$child.HasExited)''').replace('}\nif (![IO.File]::Exists("$root\\stop")) { throw \'Client timed out\' }','}\n}\nif (![IO.File]::Exists("$root\\stop")) { throw \'Client timed out\' }')
if "$window68.Finish()" not in ps or "Hidden" in ps[ps.index("function Start-StandForm"):ps.index("function Assert-StandClients")]:
    raise ValueError("Check original client")
(out/"client.ps1").write_text(ps,encoding="utf-8-sig")
for path in out.iterdir():
    files[path.name]=hashlib.sha256(path.read_bytes()).hexdigest()
(out/"manifest.json").write_text(json.dumps(dict(files=files,version="26.D20.U19",proxy_version="26.D21.P02",check_clock_request=False)))
