# Only for the disposable TASK-061 stand. Never disconnects the RDP session.
$ErrorActionPreference='Stop'
foreach ($mode in 'crash','timeout') {
    $timer=[Diagnostics.Stopwatch]::StartNew()
    do {
        if ($timer.Elapsed.TotalSeconds -gt 75) { throw "Host not ready for $mode" }
        Start-Sleep -Milliseconds 500
        $run=$null
        try { $run=[IO.File]::ReadAllText("$PSScriptRoot\start.json") | ConvertFrom-Json }
        catch [IO.IOException] {}
    } until ($run.mode -eq $mode -and !$run.local -and ![IO.File]::Exists("$PSScriptRoot\stop"))
    Write-Host "Disk test $mode"
    & "$PSHOME\powershell.exe" -NoProfile -File "$PSScriptRoot\client.ps1" -DiskTest
    if ($LASTEXITCODE) { throw "Failed $mode" }
}
