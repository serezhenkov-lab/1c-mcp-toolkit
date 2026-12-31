# Local Standard smoke test only. No DVC, setup, registry writes or requests to installed proxies.
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$InstallRoot,
    [string]$CandidateSHA256,
    [ValidatePattern('^kit-[0-9a-f]{10}$')][string]$CandidateKit,
    [switch]$Exercise,
    [switch]$SelfTest
)
$ErrorActionPreference='Stop'
Set-StrictMode -Version Latest

function Assert-LocalPath([string]$Path) {
    if ($Path -notmatch '^[A-Za-z]:\\' -or $Path.Substring(2).Contains(':')) { throw 'Expected a local path' }
    $p=[IO.Path]::GetFullPath($Path)
    while ($p) {
        if (Test-Path -LiteralPath $p) {
            if ((Get-Item -LiteralPath $p -Force).Attributes -band [IO.FileAttributes]::ReparsePoint) {
                throw 'Reparse point in a protected path'
            }
        }
        $p=[IO.Path]::GetDirectoryName($p)
    }
}
function Assert-StandPlan($Plan, $Protected, $Busy) {
    if ($Plan.Port -lt 1024 -or $Plan.Port -gt 65535 -or $Plan.Port -in @(6004,49371) -or
        $Busy -contains $Plan.Port) { throw 'Port conflict' }
    if ($Plan.DVC -or $Plan.DLL -or $Plan.AddIn -or $Plan.Startup) { throw 'Integration conflict' }
    $root=[IO.Path]::GetFullPath($Plan.Root).TrimEnd('\')
    Assert-LocalPath $root
    if ((Test-Path -LiteralPath $root) -or [IO.Path]::GetDirectoryName($root) -ne $scratch) {throw 'Root conflict'}
    foreach ($p in $Protected) {
        if (!$p) { throw 'Unknown protected resource' }
        $p=[IO.Path]::GetFullPath($p).TrimEnd('\')
        if (($root+'\').StartsWith($p+'\',[StringComparison]::OrdinalIgnoreCase) -or
            ($p+'\').StartsWith($root+'\',[StringComparison]::OrdinalIgnoreCase)) {throw 'Profile conflict'}
    }
    foreach ($key in $layout.Keys) {
        if ($Plan[$key] -ne (Join-Path $root $layout[$key])) {throw 'Path conflict'}
    }
}
function Get-Listeners {
    # No HTTP or MCP request. Read only the local TCP owner table.
    Get-NetTCPConnection -State Listen -ErrorAction Stop
}
function Get-Baseline {
    $listeners=@(Get-Listeners)
    $result=[ordered]@{}
    foreach ($port in 6004,49371) {
        $l=@($listeners | Where-Object LocalPort -eq $port)
        if ($port -eq 49371 -and !$l.Count) {continue}
        if ($l.Count -ne 1 -or $l[0].LocalAddress -ne '127.0.0.1') { throw "Cannot verify listener $port" }
        $p=Get-Process -Id $l[0].OwningProcess -IncludeUserName
        if (!$p.Path -or $p.UserName -ne [Security.Principal.WindowsIdentity]::GetCurrent().Name -or
            $p.ProcessName -ne 'toolkit-proxy' -or ($port -eq 6004 -and $p.Path -ne "$InstallRoot\toolkit-proxy.exe")) {
            throw "Unexpected owner for $port"
        }
        $result["listener$port"]="$($p.Id) $($p.StartTime.ToUniversalTime().ToString('o'))"
        $result["exe$port"]=(Get-FileHash -LiteralPath $p.Path).Hash
    }
    if ($result.Contains('listener49371') -and $result.listener6004 -eq $result.listener49371) {throw 'Shared process'}
    foreach ($name in 'config.json','installation.json','MCP_Toolkit.epf','Agent\Setup.ps1','Agent\toolkit-agent.exe') {
        $result[$name]=(Get-FileHash -LiteralPath (Join-Path $InstallRoot $name)).Hash
    }
    $previous=''
    foreach ($suffix in '','-Dev') {
        $key="HKCU:\Software\Microsoft\Terminal Server Client\Default\AddIns\1CMCPToolkitDVC$suffix"
        if (Test-Path -LiteralPath $key) {
            $dll=(Get-Item -LiteralPath $key).GetValue('Name')
            Assert-LocalPath $dll
            if ($dll -eq $previous) {throw 'Shared plugin'}
            $previous=$dll
            $result["slot$suffix"]=[Convert]::ToHexString([Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($dll)))
            $result["dll$suffix"]=(Get-FileHash -LiteralPath $dll).Hash
        } elseif (!$suffix -or $result.Contains('listener49371')) {throw 'Cannot verify plugin'}
        $shortcut=Join-Path $startup "1C MCP Toolkit Agent$suffix.lnk"
        $result["startup$suffix"]=if (Test-Path -LiteralPath $shortcut) {(Get-FileHash -LiteralPath $shortcut).Hash} else {'absent'}
    }
    return ($result | ConvertTo-Json -Compress)
}
function Assert-Continuity([string]$Phase) {
    $current=Get-Baseline
    Write-Output "$([datetime]::UtcNow.ToString('o')) $Phase $current"
    if ($current -cne $baseline) {throw 'Observation changed, stop the test'}
}
function Invoke-StandCycle([string]$Phase, [string]$Source) {
    Assert-Continuity "before-$Phase"
    if ((Get-Listeners).LocalPort -contains $plan.Port) {throw 'Stand port in use'}
    foreach ($key in $layout.Keys) {Assert-LocalPath $plan[$key]}
    $target=Join-Path $plan.Root "$Phase.exe"
    [IO.File]::Copy($Source,$target,$false)
    if ($Source -eq $new -and (Get-FileHash -LiteralPath $target).Hash -ne $CandidateSHA256) {throw 'Unexpected candidate'}
    if ((Get-FileHash -LiteralPath $target).Hash -ne (Get-FileHash -LiteralPath $Source).Hash) {throw 'Copy mismatch'}
    if ([IO.File]::ReadAllText($plan.Config) -cne $config) {throw 'Unexpected stand configuration'}
    $info=[Diagnostics.ProcessStartInfo]::new($target)
    $info.UseShellExecute=$false
    $info.CreateNoWindow=$true
    $info.WindowStyle='Hidden'
    $info.WorkingDirectory=$plan.Root
    foreach ($name in 'LOCALAPPDATA','APPDATA','TEMP','TMP') {$info.Environment[$name]=$plan.Profile}
    [void]$info.Environment.Remove('OPERATION_JOURNAL_DIR')
    foreach ($arg in '-config',$plan.Config,'-exchange',$plan.Exchange,'-journal-copy',$plan.Journal) {
        $info.ArgumentList.Add($arg)
    }
    $child=[Diagnostics.Process]::Start($info)
    try {
        $deadline=[datetime]::UtcNow.AddSeconds(15)
        do {
            Start-Sleep -Milliseconds 200
            if ($child.HasExited) {throw "Child exited $($child.ExitCode)"}
            $socket=@(Get-Listeners | Where-Object LocalPort -eq $plan.Port)
        } until ($socket.Count -or [datetime]::UtcNow -ge $deadline)
        if ($socket.Count -ne 1 -or $socket[0].OwningProcess -ne $child.Id -or
            $socket[0].LocalAddress -ne '127.0.0.1' -or $child.HasExited) {throw 'Wrong stand listener'}
        $health=Invoke-WebRequest -Uri "http://127.0.0.1:$($plan.Port)/health" -NoProxy -MaximumRedirection 0 -TimeoutSec 5
        if ($health.StatusCode -ne 200 -or $child.HasExited -or !(Test-Path -LiteralPath $plan.Journal -PathType Leaf)) {throw 'Stand failed'}
        $ui=Invoke-WebRequest -Uri "http://127.0.0.1:$($plan.Port)/ui/" -NoProxy -MaximumRedirection 0 -TimeoutSec 5 -SkipHttpErrorCheck
        if ($ui.StatusCode -ne 404 -or $child.HasExited) {throw 'Disabled monitor still exposed'}
        Write-Output "$Phase port=$($plan.Port) pid=$($child.Id) HTTP=$($health.StatusCode) UI=$($ui.StatusCode)"
        Assert-Continuity "during-$Phase"
    } finally {
        # Only this process handle, never by name or a PID from the TCP table.
        if (!$child.HasExited) {$child.Kill(); if (!$child.WaitForExit(10000)) {throw 'Stand did not stop'}}
        $child.Dispose()
        Assert-Continuity "after-$Phase"
    }
}

$scratch=[IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..\..\..\.local'))
$root=Join-Path $scratch ('proxy-check-'+[guid]::NewGuid().ToString('N'))
$layout=@{Config='config.json';Exchange='exchange';Profile='profile';Journal='journal\operations.sqlite3'}
$plan=@{Port=51001;Root=$root;DVC=$false;DLL='';AddIn='';Startup=''}
foreach ($key in $layout.Keys) {$plan[$key]=Join-Path $root $layout[$key]}
if ($SelfTest) {
    $protected=@($InstallRoot)
    Assert-StandPlan $plan $protected @()
    $cases=@{Port=6004;Root=$InstallRoot;DVC=$true;DLL='MCPRdpPlugin.dll';AddIn='1CMCPToolkitDVC';Startup='shortcut';
        Config=$InstallRoot;Exchange=$InstallRoot;Profile=$InstallRoot;Journal=$InstallRoot}
    foreach ($k in $cases.Keys) {
        $bad=$plan.Clone()
        $bad[$k]=$cases[$k]
        try {Assert-StandPlan $bad $protected @(); throw "Missed $k"} catch {if ($_.Exception.Message -notlike '* conflict') {throw}}
    }
    try {Assert-StandPlan $plan $protected @($plan.Port);throw 'Missed busy port'} catch {if ($_.Exception.Message -ne 'Port conflict') {throw}}
    try {Assert-StandPlan $plan @($scratch) @();throw 'Missed overlap'} catch {if ($_.Exception.Message -ne 'Profile conflict') {throw}}
    if (Test-Path -LiteralPath $root) {throw 'Write during preflight'}
    Write-Output '12 conflicts refused before setup'
    return
}
$InstallRoot=(Get-Item -LiteralPath $InstallRoot).FullName
$startup=[Environment]::GetFolderPath('Startup')
$local=[Environment]::GetFolderPath('LocalApplicationData')
if (!$local -or !$startup -or $env:OPERATION_JOURNAL_DIR) {throw 'Cannot confirm default resources'}
$protected=@($InstallRoot,$local,$startup)
foreach ($path in $protected) {Assert-LocalPath $path}
$baseline=Get-Baseline
Write-Output "$([datetime]::UtcNow.ToString('o')) initial $baseline"
if (!$Exercise) {return}
if ($CandidateSHA256 -notmatch '^[0-9a-f]{64}$') {throw 'Supply the expected candidate hash'}
$old=[IO.Path]::GetFullPath((Join-Path $scratch '..\build\toolkit-proxy__26_D28_S18.exe'))
$new=Join-Path $scratch 'isolation-candidate.exe'
if ($CandidateKit) {$new=Join-Path $scratch "$CandidateKit\toolkit-proxy.exe"}
foreach ($path in $old,$new) {Assert-LocalPath $path; if (!(Test-Path -LiteralPath $path -PathType Leaf)) {throw 'Build the local candidate first'}}
if ((Get-FileHash -LiteralPath $old).Hash -ne '2D0814670DBE3733A7C9C11FEBB55C3790AB4A4A37E9EF46E3A4406A6AA5121A') {throw 'Wrong S18 binary'}
if ((Get-FileHash -LiteralPath $new).Hash -ne $CandidateSHA256) {throw 'Wrong candidate'}
$listener=[Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback,0)
$busy=(Get-Listeners).LocalPort
try {
    $listener.Start()
    $plan.Port=$listener.LocalEndpoint.Port
    Assert-StandPlan $plan $protected $busy
    New-Item -ItemType Directory -Path $plan.Root -ErrorAction Stop | Out-Null
    New-Item -ItemType Directory -Path $plan.Profile,$plan.Exchange,(Split-Path $plan.Journal) | Out-Null
    $config=@{rdp_environment='standard';port=$plan.Port;channels=@();rdp_dvc=$false;auto_register=$false;monitor=@{enabled=$false}} | ConvertTo-Json -Compress
    [IO.File]::WriteAllText($plan.Config,$config)
} finally {$listener.Stop()}
Invoke-StandCycle 'start' $new
Invoke-StandCycle 'restart' $new
Invoke-StandCycle 'rollback' $old
Write-Output 'Stand stopped. No missed checkpoints.'
