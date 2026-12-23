# One launcher for all runs. The host supplies data, never shell commands.
param([switch]$LocalTest)
$ErrorActionPreference = 'Stop'
$remote = $PSScriptRoot.StartsWith('\\tsclient\', [StringComparison]::OrdinalIgnoreCase)
if ($LocalTest -eq $remote) { throw 'Use the redirected \\tsclient\ drive on RDP' }
$runs = Join-Path $PSScriptRoot 'runs'
if (![IO.File]::Exists("$runs\summary.json")) { throw 'Start suite.py on the host first' }
$manifest = Get-Content -LiteralPath "$PSScriptRoot\manifest.json" -Raw | ConvertFrom-Json
$engine = if ($PSVersionTable.PSEdition -eq 'Core') { "$PSHOME\pwsh.exe" } else { "$PSHOME\powershell.exe" }
$summary = Get-Content -LiteralPath "$runs\summary.json" -Raw | ConvertFrom-Json
$first = $summary.first
if ($first -notin @(1,4,5,6)) { throw 'Invalid first case' }
$total = $summary.total
if ($total -notin @(2,6) -or $first -gt $total) { throw 'Invalid series' }
# Release the summary handle before signalling the host to replace it.
[IO.File]::Open("$runs\client.lock", 'CreateNew', 'Write', 'None').Dispose()
foreach ($index in $first..$total) {
    $case = Join-Path $runs "$index"
    try {
        $timer = [Diagnostics.Stopwatch]::StartNew()
        while (![IO.File]::Exists("$case\start.json")) {
            if ([IO.File]::Exists("$runs\stop") -or $timer.Elapsed.TotalMinutes -gt 6) {
                throw 'Host stopped or timed out'
            }
            Start-Sleep -Milliseconds 500
        }
        $run = Get-Content -LiteralPath "$case\start.json" -Raw | ConvertFrom-Json
        if ($run.local -ne [bool]$LocalTest -or $run.id -notmatch '^[0-9a-f]{32}$') { throw 'Wrong mode or run ID' }
        $scriptPath = Join-Path $case 'client.ps1'
        if ((Get-FileHash -LiteralPath $scriptPath).Hash -ne $manifest.files.'client.ps1') { throw 'Bad client hash' }
        if ([IO.File]::Exists("$case\stop") -or [IO.File]::Exists("$runs\stop")) { throw 'Run stopped' }
        Write-Host "[$index/$total] Starting client"
        $options = @()
        if ($LocalTest) { $options += '-LocalTest' }
        & $engine -NoProfile -File $scriptPath @options
        if ($LASTEXITCODE -ne 0) { throw "Client failed in run $index" }
        [IO.File]::WriteAllText("$case\done.tmp", $run.id, [Text.Encoding]::ASCII)
        [IO.File]::Move("$case\done.tmp", "$case\client.done")
    } catch {
        [IO.File]::WriteAllText("$case\client.failed", 'failed')
        throw
    }
}
Write-Host 'Clients stopped. Check runs/summary.json on the host.'
