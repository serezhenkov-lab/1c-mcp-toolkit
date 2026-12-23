# Windows PowerShell, one disposable copy per run. No system or account changes.
param([switch]$LocalTest)
$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot
$remote = $root.StartsWith('\\tsclient\', [StringComparison]::OrdinalIgnoreCase)
if ($LocalTest -eq $remote) { throw 'Use -LocalTest only for a local rehearsal. RDP needs \\tsclient\...' }
if (!(Test-Path -LiteralPath "$root\start.json")) { throw 'Start host.py first' }
$run = Get-Content -LiteralPath "$root\start.json" -Raw | ConvertFrom-Json
if ($run.local -ne [bool]$LocalTest -or $run.id -notmatch '^[0-9a-f]{32}$') { throw 'Run mode mismatch' }
$work = Join-Path $env:TEMP ('ToolkitRdp-' + $run.id)
New-Item -ItemType Directory -Path $work | Out-Null
$manifest = Get-Content -LiteralPath "$root\manifest.json" -Raw | ConvertFrom-Json
$files = @('1Cv8.1CD','Toolkit.epf','Legacy.epf','StandUserCheck.epf')
if ($run.deadline) { $files += 'Probe.epf' }
if ($run.load -eq 'before') { $files += 'Baseline.epf' }
if ($run.load -eq 'trace') { $files += 'Trace.epf' }
foreach ($file in $files) {
    Copy-Item -LiteralPath "$root\$file" -Destination "$work\$file"
    if ((Get-FileHash -LiteralPath "$work\$file").Hash -ne $manifest.files.$file) { throw "Checksum mismatch $file" }
}

# Verify the actual thin-client session in this disposable file database.
$exe = $env:TOOLKIT_STAND_1CV8C
if (!$exe) {
    $paths = @("$env:ProgramFiles\1cv8\8.3.*\bin\1cv8c.exe",
               "${env:ProgramFiles(x86)}\1cv8\8.3.*\bin\1cv8c.exe",
               "$env:LOCALAPPDATA\Programs\1cv8\8.3.*\bin\1cv8c.exe")
    $exe = Get-ChildItem -Path $paths -File -ErrorAction SilentlyContinue |
        Sort-Object { [version]$_.Directory.Parent.Name } -Descending |
        Select-Object -First 1 -ExpandProperty FullName
}
if (!$exe -or [IO.Path]::GetFileName($exe) -ne '1cv8c.exe' -or ![IO.File]::Exists($exe)) {
    throw 'Set TOOLKIT_STAND_1CV8C to the installed 1cv8c.exe path'
}
$version = (Get-Item -LiteralPath $exe).VersionInfo.FileVersion
Write-Output "Checking 1C $version"
$nonce = ([guid]$run.id).ToString('D')
$arguments = @('ENTERPRISE','/F',('"' + $work + '"'),'/N','MVPTester','/Execute',('"' + $work + '\StandUserCheck.epf"'),
    '/C',$nonce,'/DisableStartupDialogs','/DisableStartupMessages','/Out',('"' + $work + '\check.log"'))
$value = $null
$check = Start-Process -FilePath $exe -WindowStyle Hidden -PassThru -ArgumentList $arguments
try {
    $timer = [Diagnostics.Stopwatch]::StartNew()
    while ($timer.Elapsed.TotalSeconds -lt 90) {
        if ([IO.File]::Exists("$work\user.txt")) {
            try {
                $value = [IO.File]::ReadAllText("$work\user.txt").Trim()
                if ($value) { break }
            } catch [IO.IOException] {}
        }
        if ($check.HasExited -or [IO.File]::Exists("$root\stop")) { break }
        Start-Sleep -Milliseconds 500
    }
    if ($value -ne $nonce) { throw "User or protection check failed. See $work\check.log" }
} finally {
    if (!$check.HasExited) {
        Stop-Process -InputObject $check -Force
        if (!$check.WaitForExit(10000)) { throw 'User check did not stop' }
    }
}
Write-Output "MVPTester, warning off, $version"

function Write-StandSnapshot($Name,$Value) {
    $text = ConvertTo-Json -InputObject $Value -Depth 6 -Compress
    [IO.File]::WriteAllText("$root\$Name.tmp",$text)
    [IO.File]::Move("$root\$Name.tmp","$root\$Name.json")
}
function Start-StandForm($channel,$file) {
    # Stagger cold starts in the same file database, including both load variants.
    if ($children.Count) {
        Start-Sleep -Seconds 8
        if ([IO.File]::Exists("$root\stop")) { throw 'Host stopped' }
        Assert-StandClients
    }
    $arguments = @('ENTERPRISE','/F',('"' + $work + '"'),'/N','MVPTester','/Execute',('"' + $work + '\' + $file + '"'),
        '/C',('"startup;mode=proxy;url=file://' + $root + '\exchange;channel=' + $channel + '"'),
        '/DisableStartupDialogs','/DisableStartupMessages','/Out',('"' + $work + '\' + $file + $channel + '.log"'))
    Start-Process -FilePath $exe -WindowStyle Hidden -PassThru -ArgumentList $arguments
}
function Assert-StandClients {
    foreach ($child in $children) {
        if ($child.HasExited) {
            Write-StandSnapshot 'exit' @{pid=$child.Id;code=$child.ExitCode}
            throw "Test client $($child.Id) exited with code $($child.ExitCode)"
        }
    }
}
function Test-StandTime($Name) {
    $a = "$root\$Name.source"
    $b = "$root\$Name.moved"
    $file = Get-Item -LiteralPath $a
    $before = $file.LastWriteTimeUtc.Ticks.ToString()
    [IO.File]::Move($a,$b)
    $after = (Get-Item -LiteralPath $b).LastWriteTimeUtc.Ticks.ToString()
    Write-StandSnapshot $Name @{before=$before;after=$after;clientUtc=[DateTime]::UtcNow.ToString('o')}
}
function Read-StandIO {
    foreach ($child in $children) {
        $process = Get-CimInstance -ClassName Win32_Process -Filter ('ProcessId=' + $child.Id)
        if (!$process) { throw 'Test process unavailable' }
        [pscustomobject]@{read=$process.ReadOperationCount;write=$process.WriteOperationCount;other=$process.OtherOperationCount}
    }
}
$children = @()
try {
    Test-StandTime 'first'
    if ($run.load -eq 'trace') {
        $started = [DateTime]::UtcNow
        $children += Start-StandForm '100' 'Trace.epf'
    } elseif ($run.load -eq 'control') {
        $children += Start-StandForm '100' 'Toolkit.epf'
    } elseif ($run.load) {
        $epf = if ($run.load -eq 'before') {'Baseline.epf'} else {'Toolkit.epf'}
        $children += Start-StandForm '100' $epf
        $children += Start-StandForm '100' $epf
    } elseif ($run.deadline) {
        $route = if ($run.dynamic) { '101' } else { '100' }
        $children += Start-StandForm $route 'Probe.epf'
    } else {
        $children += Start-StandForm '100' 'Toolkit.epf'
        $children += Start-StandForm '100' 'Legacy.epf'
        $children += Start-StandForm '101' 'Toolkit.epf'
    }
    Write-StandSnapshot 'ready' @{id=$run.id;version=$version;userChecked=$true;remote=$remote}
    $limit = [DateTime]::UtcNow.AddMinutes(45)
    $promptShown = $false
    while ([DateTime]::UtcNow -lt $limit) {
        Start-Sleep -Seconds 2
        Assert-StandClients
        try {
            if ([IO.File]::Exists("$root\stop")) {break}
            if ($run.load -eq 'trace' -and ![IO.File]::Exists("$root\trace.json")) {
                $trace = @(Get-ChildItem -LiteralPath $env:TEMP -Filter 'Toolkit059-*.json' -File |
                    Where-Object { $_.LastWriteTimeUtc -ge $started })
                if ($trace.Count -gt 1) { throw 'Ambiguous trace' }
                if ($trace.Count -eq 1) {
                    Copy-Item -LiteralPath $trace[0].FullName -Destination "$root\trace.tmp"
                    [IO.File]::Move("$root\trace.tmp","$root\trace.json")
                }
            }
            if ($remote -and !$promptShown -and [IO.File]::Exists("$root\disconnect.json") -and
                ![IO.File]::Exists("$root\second.source") -and ![IO.File]::Exists("$root\second.moved")) {
                $signal = [IO.File]::ReadAllText("$root\disconnect.json") | ConvertFrom-Json
                if ($signal.id -ne $run.id) { throw 'Wrong disconnect signal' }
                $promptShown = $true
                Write-Host '>>> DISCONNECT RDP NOW <<<   Close RDP, do not sign out. Wait for chat.' -ForegroundColor Yellow -BackgroundColor DarkRed
            }
            if ($run.load -and [IO.File]::Exists("$root\measure") -and ![IO.File]::Exists("$root\io.json")) {
                $sample = @(Read-StandIO)
                $timer = [Diagnostics.Stopwatch]::StartNew()
                Start-Sleep -Seconds 20
                $after = @(Read-StandIO)
                Write-StandSnapshot 'io' @{before=$sample;after=$after;elapsed_ms=$timer.ElapsedMilliseconds}
            }
            if ([IO.File]::Exists("$root\second.source")) {Test-StandTime 'second'}
        } catch [IO.IOException] { continue }
    }
} finally {
    foreach ($child in $children) {
        if (!$child.HasExited) {
            Stop-Process -InputObject $child -Force
            if (!$child.WaitForExit(10000)) { throw 'Test process did not stop' }
        }
    }
}
if (![IO.File]::Exists("$root\stop")) { throw 'Client timed out' }
