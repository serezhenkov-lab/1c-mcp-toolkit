# Two copies of the same newly seeded demo. Only read calls after cloning.
param([Parameter(Mandatory)][string]$FixtureEpf, [Parameter(Mandatory)][string]$Epf)
$ErrorActionPreference = 'Stop'
$root = (Resolve-Path "$PSScriptRoot/../..").Path
$path = (Resolve-Path -LiteralPath $Epf).Path
if (!$path.StartsWith("$root\.local\") -or (Get-Item -LiteralPath $path).LinkType) {throw 'Use a local build'}
# The separate process releases the COM connection before we copy the database.
$seed = @(pwsh -NoProfile -File "$PSScriptRoot/prepare.ps1" -FixtureEpf $FixtureEpf)
if ($LASTEXITCODE -or $seed.Count -lt 1) {throw 'Preparation failed'}
$source = Get-Item -LiteralPath $seed[0]
if ($source.Parent.FullName -ne "$root\.local" -or $source.Name -notmatch '^catalog-session-[a-f0-9]{32}$' -or $source.LinkType) {
    throw 'Unexpected seed'
}
$doc = (Get-Content -LiteralPath "$source/links.json" -Raw | ConvertFrom-Json)[0]
$work = New-Item -Type Directory (Join-Path "$root/.local" ('catalog-session-' + [guid]::NewGuid().ToString('N')))
foreach ($key in 'qa1','qa2') {
    $dir = New-Item -Type Directory "$work/$key"
    Copy-Item -LiteralPath "$source/qa1/1Cv8.1CD" -Destination "$dir/1Cv8.1CD"
}
if ((Get-FileHash "$work/qa1/1Cv8.1CD").Hash -ne (Get-FileHash "$work/qa2/1Cv8.1CD").Hash) {throw 'Copy mismatch'}
. "$root/go-proxy/channel_preflight.ps1" -Stand $work.FullName
function Invoke-BaselineComparison($processor, [hashtable]$options) {
    $json = @{tool='compare_objects';params=$options} | ConvertTo-Json -Compress -Depth 10
    $type = $processor.GetType()
    $cmd = $type.InvokeMember('ПрочитатьJSON2','InvokeMethod',$null,$processor,(,$json.ToString()))
    $answer = $type.InvokeMember('ВыполнитьКомандуНаСервере','InvokeMethod',$null,$processor,(,$cmd))
    $type.InvokeMember('ЗаписатьJSON2','InvokeMethod',$null,$processor,(,$answer)) | ConvertFrom-Json -AsHashtable
}
$params = @{mode='capture';right=$doc;fields=@('Номенклатура','Количество');table='СписокНоменклатуры';match='multiset'}
foreach ($key in 'qa1','qa2') {
    $con = [TestStand]::Open((Resolve-Path "$work/$key").Path, 'MVPTester')
    $external = Read-TestProperty $con 'ВнешниеОбработки'
    $processor = $external.GetType().InvokeMember('Создать','InvokeMethod',$null,$external,@($path,$true))
    if ($key -eq 'qa1') {
        $cap = Invoke-BaselineComparison $processor $params
        if (!$cap.data.baseline) {throw 'Missing baseline'}
        $params.mode = 'baseline'
        $params.baseline = $cap.data.baseline
        $same = Invoke-BaselineComparison $processor $params
        if (!$same.data.sections[0].equal) {throw 'Local control failed'}
    } else {
        $foreign = Invoke-BaselineComparison $processor $params
        if ($foreign.success -or $foreign.error -ne 'baseline_mismatch') {throw 'Foreign baseline accepted'}
    }
}
Write-Output 'Same database accepted, identical copy rejected'
