# Run in a disposable local profile without a registered Toolkit plugin.
param([Parameter(Mandatory=$true)]$Previous,[Parameter(Mandatory=$true)]$Current,
    [ValidateSet('PC','Terminal','Agent')][string]$Side='PC',[switch]$KeepCurrent,[string]$TestProfile)
$ErrorActionPreference='Stop'
$old=(Resolve-Path "$Previous\$Side\Setup.ps1").Path
$new=(Resolve-Path "$Current\$Side\Setup.ps1").Path
$options=@{Stand=$true}
if ($TestProfile) {
    $options.TestProfile=$TestProfile
    foreach ($setup in $old,$new) {
        if (!(Get-Command $setup).Parameters.ContainsKey('TestProfile')) { throw 'Both packages must support isolated profiles' }
        if (!(& $setup Verify @options).Verified) { throw 'Kit verification failed' }
    }
}
function Assert-Kit($result,[bool]$installed,[bool]$registered) {
    if ($result.Installed -ne $installed -or $result.Registered -ne ($registered -and $Side -eq 'PC')) {
        throw "Unexpected state: $($result | ConvertTo-Json -Compress)"
    }
}
$a=& $old Status @options
$b=& $new Status @options
if ($a.Installed -or $b.Installed -or $a.ActiveDLL -or $b.ActiveDLL -or $a.Version -eq $b.Version) {
    throw 'Need two distinct versions and a clean stand'
}
Assert-Kit (& $old Install @options) $true $true
Assert-Kit (& $old Install @options) $true $true
Write-Output "$Side installed twice $($a.Version)"
Assert-Kit (& $new Install @options) $true $true
Assert-Kit (& $old Status @options) $true $false
if ($Side -eq 'PC') {
    Assert-Kit (& $old Unregister @options) $true $false
    Assert-Kit (& $new Status @options) $true $true
    Assert-Kit (& $new Unregister @options) $true $false
    Assert-Kit (& $new Unregister @options) $true $false
    if ((& $new Status @options).ActiveDLL) { throw 'Registration remains' }
    Write-Output 'Unregister inactive and active versions OK'
}
Assert-Kit (& $old Install @options) $true $true
Assert-Kit (& $new Install @options) $true $true
Assert-Kit (& $old Remove @options) $false $false
Assert-Kit (& $new Status @options) $true $true
if (Test-Path -LiteralPath $a.Directory) { throw 'Old version remains' }
Write-Output "$Side update, rollback, upgrade, old removal OK $($b.Version)"
if (!$KeepCurrent) {
    Assert-Kit (& $new Remove @options) $false $false
    Assert-Kit (& $new Remove @options) $false $false
    if (Test-Path -LiteralPath $b.Directory) { throw 'Current version remains' }
    Write-Output "$Side removed"
}
