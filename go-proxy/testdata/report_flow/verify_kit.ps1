# Run from go-proxy. The test driver uses temporary local profiles, not mstsc.
[CmdletBinding()]
param([Parameter(Mandatory=$true)][string]$Kit)
$ErrorActionPreference='Stop'
function Get-ReportFixtureDigest{
@'
from pathlib import Path
from hashlib import sha256
h=sha256()
files=set(Path('.').rglob('*.go'))
for f in ['go.mod','go.sum','catalog.json','internal/rdptasks/demo.bat','internal/rdptasks/demo.ps1','../native_components/MCPRdpPlugin/plugin.cpp','../native_components/MCPRdpPlugin/build.cmd']:
 files.add(Path(f))
files.update(Path('monitor').glob('*'))
files=sorted((p.as_posix(),p) for p in files if p.is_file())
for name,p in files:
 h.update((name+' '+sha256(p.read_bytes()).hexdigest()+'\n').encode())
print('sources',len(files),h.hexdigest())
'@ | python -X utf8 -
if($LASTEXITCODE){throw 'sources'}
$testHash=Get-FileHash -Algorithm SHA256 -LiteralPath 'testdata/report_flow/verify.py'
"verify.py $($testHash.Hash)"
foreach($f in @("toolkit-proxy.exe","toolkit-agent.exe","MCPRdpPlugin.dll","scenario.test.exe")){
 $hash=Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $stand $f)
 "$f $($hash.Hash)"
}
}

$stand=(Resolve-Path -LiteralPath $Kit -ErrorAction Stop).Path
if(!(Test-Path -LiteralPath 'testdata/report_flow/verify.py')){throw 'Run from go-proxy'}
function Invoke-ReportTest([string]$Pattern){
    $lines = & "$stand\scenario.test.exe" '-test.run' $Pattern '-test.v' '-test.timeout' 60s
    $lines
    if ($LASTEXITCODE -or ($lines -match '--- SKIP:|no tests to run') -or !($lines -match '--- PASS:')) {
        throw "Incomplete test: $Pattern"
    }
}
$before=Get-ReportFixtureDigest
$before
Invoke-ReportTest '^TestReportBuiltins$'
Invoke-ReportTest '^TestReport(Compatibility|Catalog|LostReply)$'
python -B testdata/report_flow/verify.py "$stand\scenario.test.exe"
if($LASTEXITCODE){throw 'recipe'}
Invoke-ReportTest '^TestReportBuiltins$'
$after=Get-ReportFixtureDigest
if(Compare-Object $before $after){throw 'changes detected'}
'Same sources and binaries'
