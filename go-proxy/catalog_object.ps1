# Compare two local EPFs without a form, using only the disposable stand.
param(
    [Parameter(Mandatory)][string]$Stand,
    [Parameter(Mandatory)][string]$Baseline,
    [Parameter(Mandatory)][string]$Probe,
    [switch]$Reads
)
$ErrorActionPreference = 'Stop'
$root = (Resolve-Path -LiteralPath "$PSScriptRoot/../.local").Path
$work = Get-Item -LiteralPath $Stand
if ($work.Parent.FullName -ne $root -or $work.Name -notlike 'catalog*' -or $work.LinkType) {
    throw 'Expected a disposable catalog stand under .local'
}
. "$PSScriptRoot/channel_preflight.ps1" -Stand $work.FullName

function Invoke-CatalogMethod($instance, $method, [object[]]$arguments) {
    return ,$instance.GetType().InvokeMember($method, 'InvokeMethod', $null, $instance, $arguments)
}

function Invoke-CatalogRead($processor, [string]$name, [hashtable]$params) {
    $json = @{tool=$name; params=$params} | ConvertTo-Json -Depth 8 -Compress
    $request = Invoke-CatalogMethod $processor 'ПрочитатьJSON2' (,$json.ToString())
    $result = Invoke-CatalogMethod $processor 'ВыполнитьКомандуНаСервере' (,$request)
    (Invoke-CatalogMethod $processor 'ЗаписатьJSON2' (,$result)) | ConvertFrom-Json -AsHashtable
}

# The preflight leaves the verified qa2 connection open.
$external = Read-TestProperty $con 'ВнешниеОбработки'
$expected = 'execute_code','execute_query','find_references_to_object','get_access_rights',
            'get_event_log','get_link_of_object','get_metadata','get_object_by_link'
$original = $null
foreach ($epf in $Baseline, $Probe) {
    $path = (Resolve-Path -LiteralPath $epf).Path
    $processor = Invoke-CatalogMethod $external 'Создать' @($path, $true)
    $context = Invoke-CatalogMethod $processor 'СоздатьКонтекстРантайма' @(
        [guid]::NewGuid().ToString(), [guid]::NewGuid().ToString(), 1, 'MVPTester')
    $schemas = Invoke-CatalogMethod $processor 'ПолучитьСхемыИнструментов' (,$context)
    $text = Invoke-CatalogMethod $processor 'ЗаписатьJSON2' (,$schemas)
    $tools = ($text | ConvertFrom-Json -AsHashtable -Depth 80).tools
    if (Compare-Object $expected $tools.name -CaseSensitive) { throw 'Unexpected server catalog' }
    if ($original -and $original -cne $text) { throw 'Server schema changed after adding form reader' }
    $original = $text
    $code = $tools | Where-Object { $_.name -eq 'execute_code' }
    if (($code.inputSchema.properties.execution_context.enum -join ',') -cne 'server') {
        throw 'Unexpected execution context'
    }
    $reply = Invoke-CatalogRead $processor 'execute_query' @{query='ВЫБРАТЬ 42 КАК Ответ';limit=1}
    if (!$reply.success -or $reply.data.Count -ne 1 -or $reply.data[0].Ответ -ne 42) { throw 'Query failed' }
    if ($Reads) {
        $inputs = [ordered]@{}
        foreach ($tool in $tools) { $inputs[$tool.name] = $tool.inputSchema }
        $inputs | ConvertTo-Json -Depth 80 | Set-Content -LiteralPath (Join-Path $work.FullName "server-object.json") -Encoding utf8NoBOM
        $fixture = Invoke-CatalogRead $processor 'execute_query' @{query='ВЫБРАТЬ ПЕРВЫЕ 1 Т.Ссылка КАК Объект ИЗ Справочник.Номенклатура КАК Т'}
        if (!$fixture.success -or !$fixture.data[0].Объект) { throw 'Demo item missing' }
        $ref = $fixture.data[0].Объект
        $link = Invoke-CatalogRead $processor 'get_link_of_object' @{object_description=$ref}
        if (!$link.success -or !$link.data) { throw 'Item link missing' }
        $cases = [ordered]@{
            'get_metadata' = @{filter='Справочник.Номенклатура'; limit=2}
            'get_access_rights' = @{metadata_object='Справочник.Номенклатура'; user_name='MVPTester'}
            'get_event_log' = @{limit=2}
            'get_object_by_link' = @{link=$link.data}
            'find_references_to_object' = @{target_object_description=$ref; search_scope=@('documents'); limit_hits=3}
        }
        foreach ($case in $cases.GetEnumerator()) {
            $result = Invoke-CatalogRead $processor $case.Key $case.Value
            if (!$result.success) { throw "Read failed $($case.Key)" }
            Write-Output "read OK $($case.Key)"
        }
    }
    $denied = Invoke-CatalogRead $processor 'catalog_probe' @{value='probe'}
    if ($denied.success -ne $false -or !$denied.error) { throw 'Form reader reached the server' }
    Write-Output "$(Split-Path -Leaf $path) server only, query OK, probe denied, $($tools.name -join ',')"
}
