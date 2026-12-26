# Серверный исполнитель без формы. Только временные копии известной учебной базы.
param(
    [Parameter(Mandatory)][string]$Epf,
    [Parameter(Mandatory)][ValidateSet('baseline','current','controlled','restricted')][string]$Mode,
    [string]$RestrictedFixture,
    [ValidatePattern('^[a-fA-F0-9]{64}$')][string]$RestrictedHash='178833ef644ea063a1b385d420c8ae189f6e0b8c8e082986fbfcb759064f0b21'
)
$ErrorActionPreference = 'Stop'
$path = (Resolve-Path -LiteralPath $Epf).Path
$root = (Resolve-Path (Join-Path $PSScriptRoot '../.local')).Path
if ($Mode -eq 'restricted') {
    if (!$RestrictedFixture) { throw 'Specify -RestrictedFixture for the prepared demo database' }
    $fixture = Get-Item -LiteralPath $RestrictedFixture
    if ($fixture.PSIsContainer) { $fixture = Get-Item -LiteralPath (Join-Path $fixture.FullName '1Cv8.1CD') }
    if ($fixture.Name -ne '1Cv8.1CD' -or $fixture.LinkType -or
        !$fixture.FullName.StartsWith($root + [IO.Path]::DirectorySeparatorChar,[StringComparison]::OrdinalIgnoreCase)) {
        throw 'A disposable local file database under .local is required'
    }
    for ($parent=$fixture.Directory; $parent.FullName -ne $root; $parent=$parent.Parent) {
        if (!$parent -or $parent.LinkType) { throw 'Expected a local directory without links' }
    }
}
$work = Join-Path $root ('channel-stand-' + [guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory $work
foreach ($key in 'qa1','qa2') {
    $dir = New-Item -ItemType Directory (Join-Path $work $key)
    $copy = Join-Path $dir.FullName '1Cv8.1CD'
    $source = "$root/core-check/db83/1Cv8.1CD"
    $expected = '45b004dfb50c7f4c9ffcaa6d8ffab48d6230ca5fe26decf8564fc64625adb01a'
    if ($Mode -eq 'restricted' -and $key -eq 'qa2') {
        $source = $fixture.FullName
        $expected = $RestrictedHash
    }
    Copy-Item -LiteralPath $source -Destination $copy
    if ((Get-FileHash -LiteralPath $copy).Hash -ne $expected) { throw 'Unexpected demo fixture' }
}
# До открытия COM-соединений проверены обе копии. Стенд не создаёт пользователей и роли.
. "$PSScriptRoot/channel_preflight.ps1" -Stand $work

function Invoke-ReferenceMethod($instance, $method, [object[]]$arguments) {
    return ,$instance.GetType().InvokeMember($method, 'InvokeMethod', $null, $instance, $arguments)
}

if ($Mode -eq 'restricted') {
    $userName='ToolkitLimited'
    $users=Read-TestProperty $con 'ПользователиИнформационнойБазы'
    $account=Invoke-ReferenceMethod $users 'НайтиПоИмени' @($userName)
    if (!$account) { throw 'Missing limited test user in the prepared demo database' }
    $assigned=$account.GetType().InvokeMember('Роли','GetProperty',$null,$account,$null)
    $roleCount = 0
    foreach ($role in $assigned) { $roleCount++ }
    if ($roleCount -ne 1) { throw 'Expected a single role' }
    $restricted=[TestStand]::Open((Join-Path $work 'qa2'),$userName)
    $logged=Read-TestProperty (Read-TestProperty $restricted 'ПользователиИнформационнойБазы') 'ТекущийПользователь' 'InvokeMethod'
    $warn=Read-TestProperty (Read-TestProperty $logged 'ЗащитаОтОпасныхДействий') 'ПредупреждатьОбОпасныхДействиях'
    if ((Read-TestProperty $logged 'Имя') -ne $userName -or $warn -ne $false) {throw 'Wrong test user or protection mode'}
    if (!(Invoke-ReferenceMethod $restricted 'РольДоступна' @('ToolkitПроверкаЧтения')) -or
            (Invoke-ReferenceMethod $restricted 'РольДоступна' @('МВППолныеПрава'))) {
        throw 'Wrong permissions'
    }
    Write-Output "qa2 $userName warning off, dedicated role only"
    $con=$restricted
}
$external = Read-TestProperty $con 'ВнешниеОбработки'
$processor = Invoke-ReferenceMethod $external 'Создать' @($path, $true)
function Invoke-ReferenceRead([string]$tool, [hashtable]$params) {
    $json = @{tool=$tool; params=$params} | ConvertTo-Json -Compress -Depth 10
    $cmd = Invoke-ReferenceMethod $processor 'ПрочитатьJSON2' (,$json.ToString())
    $reply = Invoke-ReferenceMethod $processor 'ВыполнитьКомандуНаСервере' (,$cmd)
    $text = Invoke-ReferenceMethod $processor 'ЗаписатьJSON2' (,$reply)
    return $text | ConvertFrom-Json -AsHashtable
}

foreach ($limit in 2,1) {
    $params = @{
        query='ВЫБРАТЬ &Число КАК Ответ ОБЪЕДИНИТЬ ВСЕ ВЫБРАТЬ 2 КАК Ответ УПОРЯДОЧИТЬ ПО Ответ'
        params=@{Число=1}; include_schema=$true; limit=$limit
    }
    $reply = Invoke-ReferenceRead 'execute_query' $params
    if (!$reply.success -or $reply.data.Count -ne $limit -or $reply.data[-1].Ответ -ne $limit -or
        $reply.truncated -ne ($limit -eq 1) -or 'Число' -notin $reply.schema.columns[0].types) {
        throw "Unexpected query response at limit $limit"
    }
}
$invalid = Invoke-ReferenceMethod $processor 'ПрочитатьJSON2' (,'{"query":" "}')
$errorText = Invoke-ReferenceMethod $processor 'ПроверитьИНормализоватьАргументыИнструмента' @('execute_query',$invalid)
if ($errorText -notmatch 'Query cannot be empty') { throw 'Missing argument validation' }
$bad = Invoke-ReferenceRead 'execute_query' @{query="ВЫБРАТЬ ("}
if ($bad.success -or !$bad.error) { throw 'Missing query diagnostics' }
Write-Output "$Mode query, schema, boundary, validation, diagnostics OK"

$lookup = Invoke-ReferenceRead 'execute_query' @{
    query='ВЫБРАТЬ ПЕРВЫЕ 1 Т.Ссылка КАК Цель ИЗ Справочник.Номенклатура КАК Т УПОРЯДОЧИТЬ ПО Т.Код'
}
if (!$lookup.success) { throw 'Missing demo catalog' }
if ($lookup.data.Count) {
    $target = $lookup.data[0].Цель
} else {
    Write-Output 'Empty catalog, synthetic UUID'
    $target = @{_objectRef=$true; ТипОбъекта='СправочникСсылка.Номенклатура'
        УникальныйИдентификатор='de000089-0000-4000-b000-000000000001'}
}
if ($Mode -eq 'restricted') {
    $allowed = Invoke-ReferenceRead 'execute_query' @{
        query='ВЫБРАТЬ ПЕРВЫЕ 1 Т.Номенклатура ИЗ Документ.ПриходнаяНакладная.СписокНоменклатуры КАК Т'
    }
    if (!$allowed.success) { throw 'Positive read control failed' }
    foreach ($source in 'Документ.РасходнаяНакладная.СписокНоменклатуры','РегистрНакопления.ОстаткиНоменклатуры') {
        $denied = Invoke-ReferenceRead 'execute_query' @{query="ВЫБРАТЬ ПЕРВЫЕ 1 Т.Номенклатура ИЗ $source КАК Т"}
        if ($denied.success -or $denied.error -notmatch 'прав|доступ|permission|access') { throw 'Negative read control failed' }
    }
}
$cases = if ($Mode -eq 'controlled') { @(20,11,12,13,14,15,16,17,18) } else { @(20,1) }
foreach ($case in $cases) {
    $params = @{target_object_description=$target; search_scope=@('documents','accumulation_registers')
        limit_per_meta=$case; limit_hits=$(if ($case -in 1,16,17) {1} else {200})}
    $samples = @()
    $repeats = if ($Mode -ne 'controlled' -and $case -eq 20) { 4 } else { 1 }
    for ($sample=0; $sample -lt $repeats; $sample++) {
        $timer = [Diagnostics.Stopwatch]::StartNew()
        $result = Invoke-ReferenceRead 'find_references_to_object' $params
        $timer.Stop()
        if (!$result.success) { throw 'Reference search failed' }
        $samples += [math]::Round($timer.Elapsed.TotalMilliseconds,1)
    }
    $data = $result.data
    $states = @($data.sections | ForEach-Object { $_.status }) -join ','
    Write-Output ("{0} {1} {2} ms, hits={3}, attempts={4}, success={5}, coverage={6}, states={7}, warnings={8}, truncated={9}" -f
        $Mode, $case, ($samples -join '/'), $data.total_hits, $data.candidates_checked,
        $data.candidates_succeeded, $data.coverage, $states, ($data.warnings -join ','), $data.truncated)
    if ($Mode -eq 'baseline') {
        if ($data.Contains('truncated') -or $data.Contains('coverage')) { throw 'Unexpected legacy marker' }
        continue
    }
    if ($data.candidates_checked -ne ($data.candidates_succeeded + $data.candidates_denied + $data.candidates_failed) -or
        $data.total_hits -ne $data.hits.Count) { throw 'Inconsistent counters' }
    if ($Mode -eq 'current') {
        if ($data.coverage -ne 'complete' -or $data.truncated -ne $false -or $data.candidates_succeeded -ne 3 -or
            $states -ne 'empty,empty,empty') { throw 'Incomplete normal read' }
        continue
    }
    if ($Mode -eq 'restricted') {
        if ($data.coverage -ne 'partial' -or $data.candidates_checked -ne 3 -or $data.candidates_succeeded -ne 1 -or
            $data.candidates_denied -ne 2 -or $data.candidates_failed -ne 0 -or $data.total_hits -ne 0 -or
            (($states.Split(',') | Sort-Object) -join ',') -ne 'denied,denied,empty' -or
            'denied' -notin $data.warnings -or !$data.Contains('truncated') -or $null -ne $data.truncated -or
            ($data | ConvertTo-Json -Depth 10) -match 'РасходнаяНакладная|ОстаткиНоменклатуры|СписокНоменклатуры|ВЫБРАТЬ') {
            throw 'Incorrect coverage or inaccessible metadata leaked'
        }
        continue
    }
    if ($case -ne 17 -and $data.coverage -ne 'partial') { throw "False completeness in $case" }
    $ok = switch ($case) {
        20 { $states -eq 'found,empty,denied,error' -and $data.candidates_succeeded -eq 2 -and $data.total_hits -eq 1 -and
             $data.candidates_denied -eq 1 -and $data.candidates_failed -eq 1 -and
             ($data | ConvertTo-Json -Depth 10) -notmatch 'Поле3|Поле4|ВЫБРАТЬ' }
        11 { $data.timeout_exceeded -and !$data.candidates_checked -and $null -eq $data.candidates_not_checked }
        12 { $data.timeout_exceeded -and $data.candidates_checked -eq 1 -and $data.total_hits -eq 1 }
        13 { 'context_changed' -in $data.warnings -and $data.candidates_checked -eq 1 }
        14 { 'cancelled' -in $data.warnings -and $data.candidates_checked -eq 1 }
        15 { 'byte_limit' -in $data.warnings -and $data.truncated -and !$data.total_hits }
        16 { $data.truncated -and $data.total_hits -eq 1 }
        17 { $data.coverage -eq 'complete' -and $data.truncated -eq $false -and $data.total_hits -eq 1 }
        18 { $data.timeout_exceeded -and $data.candidates_checked -eq 1 -and
             $data.candidates_not_checked -eq 3 -and $data.truncated -and !$data.total_hits }
    }
    if (!$ok) { throw "Unexpected controlled scenario $case" }
}
