$ErrorActionPreference = 'Stop'
$id = 'dvc-' + [Guid]::NewGuid().ToString('N')
$work = Join-Path $env:TEMP $id
New-Item -ItemType Directory -Path $work | Out-Null
Write-Host "Local report: $work"
$exe = Join-Path $work 'bench061.exe'
Copy-Item -LiteralPath "$PSScriptRoot\bench061.exe" -Destination $exe
$hash = (Get-FileHash -LiteralPath $exe -Algorithm SHA256).Hash
if ($hash -ne (Get-Content -LiteralPath "$PSScriptRoot\bench061.sha256" -Raw).Trim()) { throw 'EXE hash mismatch' }
[IO.File]::WriteAllText("$PSScriptRoot\$id.start",$hash)
$proc = Start-Process -FilePath $exe -ArgumentList '--rdp' -WorkingDirectory $work -PassThru -NoNewWindow -RedirectStandardOutput "$work\$id.csv" -RedirectStandardError "$work\$id.log"
# Keep the native handle available after exit on Windows PowerShell 5.1.
$null = $proc.Handle
$seen = 0
while (!$proc.WaitForExit(2000)) {
    $lines = @(Get-Content -LiteralPath "$work\$id.log")
    $lines | Select-Object -Skip $seen | ForEach-Object { Write-Host $_ }
    $seen = $lines.Count
}
$proc.WaitForExit()
Get-Content -LiteralPath "$work\$id.log" | Select-Object -Skip $seen | ForEach-Object { Write-Host $_ }
Copy-Item -LiteralPath "$work\$id.log","$work\$id.csv" -Destination $PSScriptRoot
[IO.File]::WriteAllText("$PSScriptRoot\$id.done",[string]$proc.ExitCode)
Write-Host "Report: $id"
if ($proc.ExitCode -ne 0) { throw 'Benchmark failed, check log' }
