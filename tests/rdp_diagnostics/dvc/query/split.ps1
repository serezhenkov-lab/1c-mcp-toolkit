$ErrorActionPreference = 'Stop'
foreach ($series in 0,1) {
    $clock = [Diagnostics.Stopwatch]::StartNew()
    do {
        if ($clock.Elapsed.TotalSeconds -gt 60) { throw 'Host not ready for next series' }
        Start-Sleep -Milliseconds 500
        $run = $null
        if ([IO.File]::Exists("$PSScriptRoot\start.json")) {
            try { $run = [IO.File]::ReadAllText("$PSScriptRoot\start.json") | ConvertFrom-Json }
            catch [IO.IOException] {}
        }
    } until ($null -ne $run -and $run.series -eq $series -and
        ![IO.File]::Exists("$PSScriptRoot\stop"))
    Write-Host "Series $series"
    & "$PSHOME\powershell.exe" -NoProfile -File "$PSScriptRoot\client.ps1"
    if ($LASTEXITCODE) { throw 'Stand client failed' }
}
