# Run in a disposable local profile without a registered Toolkit plugin.
param([Parameter(Mandatory=$true)]$Previous,[Parameter(Mandatory=$true)]$Current,
    [ValidateSet('PC','Terminal')][string]$Side='PC',[switch]$KeepCurrent)
$ErrorActionPreference='Stop'
$old=(Resolve-Path "$Previous\$Side\Setup.ps1").Path
$new=(Resolve-Path "$Current\$Side\Setup.ps1").Path
function Assert-Kit($result,[bool]$installed,[bool]$registered) {
    if ($result.Installed -ne $installed -or $result.Registered -ne ($registered -and $Side -eq 'PC')) {
        throw "Unexpected state: $($result | ConvertTo-Json -Compress)"
    }
}
$a=& $old Status -Stand
$b=& $new Status -Stand
if ($a.Installed -or $b.Installed -or $a.ActiveDLL -or $b.ActiveDLL -or $a.Version -eq $b.Version) {
    throw 'Need two distinct versions and a clean stand'
}
Assert-Kit (& $old Install -Stand) $true $true
Assert-Kit (& $old Install -Stand) $true $true
Write-Output "$Side installed twice $($a.Version)"
Assert-Kit (& $new Install -Stand) $true $true
Assert-Kit (& $old Status -Stand) $true $false
if ($Side -eq 'PC') {
    Assert-Kit (& $old Unregister -Stand) $true $false
    Assert-Kit (& $new Status -Stand) $true $true
    Assert-Kit (& $new Unregister -Stand) $true $false
    Assert-Kit (& $new Unregister -Stand) $true $false
    if ((& $new Status -Stand).ActiveDLL) { throw 'Registration remains' }
    Write-Output 'Unregister inactive and active versions OK'
}
Assert-Kit (& $old Install -Stand) $true $true
Assert-Kit (& $new Install -Stand) $true $true
Assert-Kit (& $old Remove -Stand) $false $false
Assert-Kit (& $new Status -Stand) $true $true
if (Test-Path -LiteralPath $a.Directory) { throw 'Old version remains' }
Write-Output "$Side update, rollback, upgrade, old removal OK $($b.Version)"
if (!$KeepCurrent) {
    Assert-Kit (& $new Remove -Stand) $false $false
    Assert-Kit (& $new Remove -Stand) $false $false
    if (Test-Path -LiteralPath $b.Directory) { throw 'Current version remains' }
    Write-Output "$Side removed"
}
