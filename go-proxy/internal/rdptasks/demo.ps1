param([Parameter(Mandatory=$true)][ValidateRange(1,30)][int]$Count)
$ErrorActionPreference = 'Stop'
for ($i = 1; $i -le $Count; $i++) {
    if ($null -eq [Console]::ReadLine()) { exit 20 }
    [Console]::WriteLine("row $i")
}
exit 0
