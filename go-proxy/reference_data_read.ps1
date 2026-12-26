# Чтение только из стенда, подготовленного reference_data_stand.ps1.
param([Parameter(Mandatory)][string]$Fixture)
$ErrorActionPreference = 'Stop'
$root = (Resolve-Path "$PSScriptRoot/../.local").Path
$standDir = Get-Item -LiteralPath $Fixture
if ($standDir.Parent.FullName -ne $root -or $standDir.Name -notmatch '^references-data-[a-f0-9]{32}$' -or
    $standDir.LinkType -or (Get-Item "$Fixture/qa1").LinkType -or (Get-Item "$Fixture/qa2").LinkType -or
    (Get-Item "$Fixture/qa1/1Cv8.1CD").LinkType -or (Get-Item "$Fixture/qa2/1Cv8.1CD").LinkType) {
    throw 'Disposable stand required'
}
. "$PSScriptRoot/channel_preflight.ps1" -Stand $Fixture

function Get-ReferenceProperty($instance, [string]$name) {
    return ,$instance.GetType().InvokeMember($name, 'GetProperty', $null, $instance, $null)
}
function Invoke-ReferenceMethod($instance, [string]$name, [object[]]$arguments) {
    return ,$instance.GetType().InvokeMember($name, 'InvokeMethod', $null, $instance, $arguments)
}
function Invoke-ReferenceRead([string]$tool, [hashtable]$params) {
    $json = @{tool=$tool; params=$params} | ConvertTo-Json -Compress -Depth 10
    $cmd = Invoke-ReferenceMethod $processor 'ПрочитатьJSON2' (,$json.ToString())
    $answer = Invoke-ReferenceMethod $processor 'ВыполнитьКомандуНаСервере' (,$cmd)
    $text = Invoke-ReferenceMethod $processor 'ЗаписатьJSON2' (,$answer)
    $result = $text | ConvertFrom-Json -AsHashtable
    if (!$result.success) { throw "Failed $tool" }
    return $result
}
function Find-ReferenceRows([int]$limit, [switch]$All) {
    $params = @{target_object_description=$target; search_scope=@('documents')
        timeout_budget_sec=5; limit_hits=$limit; limit_per_meta=20}
    if (!$All) { $params.meta_filter = @{names=@('Документ.ПриходнаяНакладная')} }
    return (Invoke-ReferenceRead 'find_references_to_object' $params).data
}

$processor = Invoke-ReferenceMethod (Get-ReferenceProperty $con 'ВнешниеОбработки') 'Создать' @("$Fixture/MCPToolkit.epf",$true)
$lookup = Invoke-ReferenceRead 'execute_query' @{
    query='ВЫБРАТЬ ПЕРВЫЕ 1 Т.Код КАК Код, Т.Ссылка КАК Цель ИЗ Справочник.Номенклатура КАК Т УПОРЯДОЧИТЬ ПО Т.Код'
}
if (!$lookup.data.Count) { throw 'Missing demo item' }
$target = $lookup.data[0].Цель
$itemCode = $lookup.data[0].Код
