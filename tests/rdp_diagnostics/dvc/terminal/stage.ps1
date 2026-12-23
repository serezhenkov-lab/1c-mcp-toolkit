# Run once in a session with C redirected. The subsequent run is entirely local.
param([switch]$Pair,[switch]$Resources,[switch]$Recovery,[switch]$Transactions)
$ErrorActionPreference='Stop'
$root=$PSScriptRoot
if (!$root.StartsWith('\\tsclient\',[StringComparison]::OrdinalIgnoreCase)) { throw 'Expected a redirected drive' }
$m=Get-Content "$root\manifest.json" -Raw | ConvertFrom-Json
if ($m.channel -notmatch '^test066-[a-f0-9]{8}$') { throw 'Bad channel' }
$dir=Join-Path $env:LOCALAPPDATA $m.channel
New-Item -ItemType Directory -Path $dir | Out-Null
foreach ($file in 'run.ps1','Toolkit.epf','StandUserCheck.epf','1Cv8.1CD') {
    Copy-Item -LiteralPath "$root\$file" -Destination "$dir\$file"
    if ((Get-FileHash "$dir\$file").Hash -ne $m.files.$file) { throw "Checksum mismatch $file" }
}
Copy-Item -LiteralPath "$root\manifest.json" -Destination "$dir\manifest.json"
Write-Output "Staged $($m.channel). Reconnect with ALL drives disabled. Then run:"
$option = if ($Pair) { ' -Pair' } else { '' }
if ($Resources) { $option += ' -Resources' }
if ($Recovery) { $option += ' -Recovery' }
if ($Transactions) { $option += ' -Transactions' }
Write-Output ('powershell.exe -NoProfile -File "$env:LOCALAPPDATA\' + $m.channel + '\run.ps1"' + $option)
