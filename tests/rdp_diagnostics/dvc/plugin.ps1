param([Parameter(Mandatory)][ValidateSet('Install','Remove')][string]$Action,
      [switch]$Query,
      [Parameter(Mandatory)][ValidatePattern('^[a-fA-F0-9]{64}$')][string]$Hash)
$ErrorActionPreference='Stop'
if (![Environment]::Is64BitProcess) { throw 'Use x64 PowerShell' }
$dir = Join-Path $env:LOCALAPPDATA 'McpToolkit\DvcBench061'
$dest = Join-Path $dir "Mcp061-$Hash.dll"
$key = 'HKCU:\Software\Microsoft\Terminal Server Client\Default\AddIns\McpToolkitBench061'
if ($Query) { $key += 'Query' }
if ($Action -eq 'Install') {
    $rel = if ($Query) { 'rdp061query\McpQ61.dll' } else { 'rdp061\Mcp061.dll' }
    $source = (Resolve-Path "$PSScriptRoot\..\..\..\.local\$rel").Path
    if (Test-Path -LiteralPath $key) { throw 'Existing registration, refusing overwrite' }
    if ((Get-FileHash -LiteralPath $source).Hash -ne $Hash) { throw 'DLL hash mismatch' }
    [IO.Directory]::CreateDirectory($dir) | Out-Null
    if (![IO.File]::Exists($dest)) { [IO.File]::Copy($source,$dest,$false) }
    if ((Get-FileHash -LiteralPath $dest).Hash -ne $Hash) { throw 'Installed DLL hash mismatch' }
    New-Item -Path $key | Out-Null
    New-ItemProperty -LiteralPath $key -Name Name -PropertyType String -Value $dest | Out-Null
    if ((Get-ItemPropertyValue -LiteralPath $key -Name Name) -ne $dest) { throw 'Registration failed' }
    Write-Host "Registered verified DLL: $dest"
} else {
    if (Test-Path -LiteralPath $key) {
        $k=Get-Item -LiteralPath $key
        if ($k.ValueCount -ne 1 -or $k.SubKeyCount -ne 0 -or $k.GetValue('Name') -ne $dest) { throw 'Registration changed' }
        Remove-Item -LiteralPath $key
    }
    if (Test-Path -LiteralPath $key) { throw 'Removal failed' }
    Write-Host 'Registration absent'
    if ((Test-Path -LiteralPath $dest) -and (Get-FileHash -LiteralPath $dest).Hash -eq $Hash) {
        Remove-Item -LiteralPath $dest -ErrorAction Continue
    }
}
