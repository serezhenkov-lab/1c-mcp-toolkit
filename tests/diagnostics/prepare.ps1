# Исходная учебная база остаётся без изменений.
param([Parameter(Mandatory)][string]$FixtureEpf, [string]$RestrictedFixture, [string]$UnitTestSkills,
    [switch]$AccessCases, [switch]$HistoryCases, [switch]$ListCases)
$ErrorActionPreference = 'Stop'
if (($HistoryCases -or $ListCases) -and !$UnitTestSkills) {throw 'The test configuration needs the metadata skills'}
if ($AccessCases -and (!$RestrictedFixture -or !$UnitTestSkills)) {throw 'Access cases need the limited fixture and skills'}
$root = (Resolve-Path "$PSScriptRoot/../..").Path
$epf = Get-Item -LiteralPath $FixtureEpf
if (!$epf.FullName.StartsWith("$root\.local\") -or $epf.LinkType) { throw 'Expected a local test build' }
$work = Join-Path "$root/.local" ('catalog-session-' + [guid]::NewGuid().ToString('N'))
$null = New-Item -Type Directory $work
foreach ($key in 'qa1','qa2') {
    $dir = New-Item -Type Directory (Join-Path $work $key)
    $copy = Join-Path $dir.FullName '1Cv8.1CD'
    $source = "$root/.local/core-check/db83/1Cv8.1CD"
    $hash = '45b004dfb50c7f4c9ffcaa6d8ffab48d6230ca5fe26decf8564fc64625adb01a'
    if ($RestrictedFixture -and $key -eq 'qa1') {
        $source = (Resolve-Path -LiteralPath $RestrictedFixture).Path
        if (!$source.StartsWith("$root\.local\") -or (Get-Item -LiteralPath $source).LinkType) {throw 'Local fixture required'}
        $hash = '178833ef644ea063a1b385d420c8ae189f6e0b8c8e082986fbfcb759064f0b21'
    }
    Copy-Item -LiteralPath $source -Destination $copy
    if ((Get-FileHash -LiteralPath $copy).Hash -ne $hash) {
        throw 'Unexpected fixture'
    }
}
Write-Output $work
if ($UnitTestSkills) {
    # Only the newly created, hash-checked qa1. No changes to user accounts.
    $cfg = Join-Path $work 'cfg'
    $args1c = @('-V8Path','C:\Program Files\1cv8\8.3.27.2342\bin',
        '-InfoBasePath',"$work\qa1",'-UserName','MVPTester','-ConfigDir',$cfg)
    powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$UnitTestSkills/db-dump-xml/scripts/db-dump-xml.ps1" @args1c -Mode Full
    if ($LASTEXITCODE) { throw 'Demo configuration dump failed' }
    $name = 'ОстаткиНоменклатуры'
    $other = 'КонтрольныеОстатки'
    $source = "AccumulationRegisters/$name.xml"
    $extra = "AccumulationRegisters/$other.xml"
    $docName = 'Documents/ПриходнаяНакладная.xml'
    $xml = Get-Content -LiteralPath "$cfg/$source" -Raw -Encoding UTF8
    $dimension = [regex]::Match($xml, '(?s)<Dimension uuid="[^"]+">.*?</Dimension>').Value
    if (!$dimension.Contains('cfg:CatalogRef.Номенклатура')) {throw 'Unexpected dimension'}
    $type = '<v8:Type>xs:string</v8:Type><v8:StringQualifiers><v8:Length>8</v8:Length><v8:AllowedLength>Variable</v8:AllowedLength></v8:StringQualifiers>'
    $unit = $dimension.Replace('<v8:Type>cfg:CatalogRef.Номенклатура</v8:Type>',$type).Replace('Номенклатура','Единица')
    $uuid = '[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}'
    $unit = $unit -replace $uuid, ([guid]::NewGuid().ToString())
    $xml = $xml.Replace($dimension,$dimension + $unit)
    Set-Content -LiteralPath "$cfg/$source" -Value $xml -Encoding utf8BOM
    $second = $xml.Replace($name,$other) -replace $uuid, { [guid]::NewGuid().ToString() }
    Set-Content -LiteralPath "$cfg/$extra" -Value $second -Encoding utf8BOM
    $files = "Configuration.xml,$source,$extra,$docName"
    if ($AccessCases) {
        $turnover = 'КонтрольныеОбороты'
        $third = $xml.Replace($name,$turnover).Replace('<RegisterType>Balance</RegisterType>',
            '<RegisterType>Turnovers</RegisterType>') -replace $uuid, { [guid]::NewGuid().ToString() }
        $third = $third -replace '(?s)<xr:StandardAttribute name="RecordType">.*?</xr:StandardAttribute>', ''
        Set-Content -LiteralPath "$cfg/AccumulationRegisters/$turnover.xml" -Value $third -Encoding utf8BOM
        $role = 'Roles/ToolkitПроверкаЧтения'
        $edit = "$UnitTestSkills/role-edit/scripts/role-edit.ps1"
        & $edit -RolePath "$cfg/$role" -Operation add-rights -Value "AccumulationRegister.${other}: Read ;; AccumulationRegister.${turnover}: Read"
        if ($LASTEXITCODE) {throw 'Cannot prepare read access'}
        & $edit -RolePath "$cfg/$role" -Operation set-rls -Value 'Document.ПриходнаяНакладная.Read: ГДЕ Дата < ДАТАВРЕМЯ(2025, 1, 15, 12, 0, 4)'
        if ($LASTEXITCODE) {throw 'Cannot prepare row restriction'}
        $files += ",AccumulationRegisters/$turnover.xml,$role/Ext/Rights.xml"
    }
    foreach ($file in 'Configuration.xml',$docName) {
        $xml = Get-Content -LiteralPath "$cfg/$file" -Raw -Encoding UTF8
        $line = ($xml -split "\r?\n" | Where-Object { $_.Contains($name) })
        if (@($line).Count -ne 1) { throw 'Unexpected list of registers' }
        $lines = $line + $line.Replace($name,$other)
        if ($AccessCases) { $lines += $line.Replace($name,$turnover) }
        Set-Content -LiteralPath "$cfg/$file" -Value $xml.Replace($line,$lines) -Encoding utf8BOM
    }
    if ($ListCases) {
        $definition = Join-Path $work 'Organizations.json'
        Set-Content -LiteralPath $definition -Encoding utf8BOM -Value '{"type":"Catalog","name":"Организации"}'
        powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$UnitTestSkills/meta-compile/scripts/meta-compile.ps1" -JsonPath $definition -OutputDir $cfg
        if ($LASTEXITCODE) {throw 'Cannot generate the test catalog'}
        powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$UnitTestSkills/meta-edit/scripts/meta-edit.ps1" -ObjectPath "$cfg/Catalogs/Номенклатура.xml" -Operation add-attribute -Value 'Организация: CatalogRef.Организации'
        if ($LASTEXITCODE) {throw 'Cannot generate the test filter'}
        $files += ',Catalogs/Организации.xml,Catalogs/Номенклатура.xml'
    }
    if ($HistoryCases) {
        $module = 'CommonModules/КонтрольИсторииToolkit'
        $definition = Join-Path $work 'History.json'
        Set-Content -LiteralPath $definition -Encoding utf8BOM -Value '{"type":"CommonModule","name":"КонтрольИсторииToolkit","server":true}'
        powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$UnitTestSkills/meta-compile/scripts/meta-compile.ps1" -JsonPath $definition -OutputDir $cfg
        if ($LASTEXITCODE) {throw 'Cannot generate the test module'}
        Copy-Item -LiteralPath "$PSScriptRoot/history.bsl" -Destination "$cfg/$module/Ext/Module.bsl"
        $files += ",$module.xml,$module/Ext/Module.bsl"
    }
    powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$UnitTestSkills/db-load-xml/scripts/db-load-xml.ps1" @args1c -Mode Partial -Files $files -UpdateDB
    if ($LASTEXITCODE) { throw 'Demo register installation failed' }
}
. "$root/go-proxy/channel_preflight.ps1" -Stand $work
$db = (Resolve-Path "$work/qa1").Path
$con = [TestStand]::Open($db, 'MVPTester')
function Set-DiagnosticTestFormat($connection) {
    $store = Read-TestProperty $connection 'ХранилищеОбщихНастроек'
    $params = @('MCPToolkit','ФорматОтветаВстроенный')
    $null = $store.GetType().InvokeMember('Сохранить','InvokeMethod',$null,$store,($params + @(0)))
    if ($store.GetType().InvokeMember('Загрузить','InvokeMethod',$null,$store,$params) -ne 0) {
        throw 'Expected JSON for the embedded test endpoint'
    }
}
if ($AccessCases -or $HistoryCases -or $ListCases) { Set-DiagnosticTestFormat $con }
$external = Read-TestProperty $con 'ВнешниеОбработки'
$processor = $external.GetType().InvokeMember('Создать','InvokeMethod',$null,$external,@($epf.FullName,$true))
$links = $processor.GetType().InvokeMember('ПодготовитьПримерДиагностики','InvokeMethod',$null,$processor,(,$db))
if (($links | ConvertFrom-Json).Count -ne 5) {throw 'Unexpected test data'}
Set-Content -LiteralPath "$work/links.json" -Value $links -Encoding UTF8
if (!$RestrictedFixture) {return}

function Invoke-DiagnosticMethod($obj, $name, [object[]]$values) {
    return ,$obj.GetType().InvokeMember($name, 'InvokeMethod', $null, $obj, $values)
}
function Read-DiagnosticResult([string]$tool, [hashtable]$params) {
    $json = @{tool=$tool; params=$params} | ConvertTo-Json -Compress -Depth 10
    $cmd = Invoke-DiagnosticMethod $processor 'ПрочитатьJSON2' (,$json.ToString())
    $answer = Invoke-DiagnosticMethod $processor 'ВыполнитьКомандуНаСервере' (,$cmd)
    (Invoke-DiagnosticMethod $processor 'ЗаписатьJSON2' (,$answer)) | ConvertFrom-Json -AsHashtable
}
$scheduleId = '87884602-8274-4dd4-b85d-c12342841aad'
function Find-DiagnosticSchedule($connection) {
    $manager = Read-TestProperty $connection 'РегламентныеЗадания'
    $uuid = Invoke-DiagnosticMethod $connection 'NewObject' @('UUID', $scheduleId)
    return Invoke-DiagnosticMethod $manager 'НайтиПоУникальномуИдентификатору' (,$uuid)
}
if ($AccessCases -and $null -ne (Find-DiagnosticSchedule $con)) {throw 'Unexpected test schedule'}
$con = [TestStand]::Open($db, 'ToolkitLimited')
$logged = Read-TestProperty (Read-TestProperty $con 'ПользователиИнформационнойБазы') 'ТекущийПользователь' 'InvokeMethod'
if ((Read-TestProperty $logged 'Имя') -ne 'ToolkitLimited' -or
    (Read-TestProperty (Read-TestProperty $logged 'ЗащитаОтОпасныхДействий') 'ПредупреждатьОбОпасныхДействиях') -ne $false -or
    !(Invoke-DiagnosticMethod $con 'РольДоступна' @('ToolkitПроверкаЧтения')) -or
    (Invoke-DiagnosticMethod $con 'РольДоступна' @('МВППолныеПрава'))) {throw 'Limited user not confirmed'}
$external = Read-TestProperty $con 'ВнешниеОбработки'
$processor = Invoke-DiagnosticMethod $external 'Создать' @($epf.FullName,$true)
$doc = ($links | ConvertFrom-Json)[0]
$reg = 'РегистрНакопления.ОстаткиНоменклатуры'
$result = Read-DiagnosticResult 'inspect_document' @{link=$doc;registers=@(
    @{name=$reg;resources=@('Количество')},@{name='РегистрСведений.Отсутствует';resources=@('Количество')})}
if ($result.data.coverage -ne 'partial' -or ($result.data.sections.status -join ',') -ne 'ok,denied,unsupported' -or
    $result.data.sections[1].ContainsKey('groups')) {throw "Unexpected movement access $($result.error) $($result.data.sections.status)"}
$result = Read-DiagnosticResult 'compare_objects' @{mode='live';left=$doc;right=$doc;register=$reg;fields=@('Количество');match='multiset'}
if ($result.error -ne 'register_denied') {throw 'Expected register denial'}
$result = Read-DiagnosticResult 'explain_access' @{metadata_object='Справочник.Номенклатура';roles_filter=@('ToolkitПроверкаЧтения')
    rights_filter=@('Чтение','Изменение','НетТакогоПрава','Проведение')}
if (($result.data.sections[0].checks.status -join ',') -ne 'allowed,denied,error,not_applicable') {throw 'Unexpected role checks'}
Write-Output 'ToolkitLimited, warning off. Register denied. Role checks OK.'
if ($AccessCases) {
    Set-DiagnosticTestFormat $con
    $result = Read-DiagnosticResult 'inspect_document' @{link=($links | ConvertFrom-Json)[1];registers=@(
        @{name='РегистрНакопления.КонтрольныеОстатки';resources=@('Количество')},
        @{name=$reg;resources=@('Количество')},
        @{name='РегистрНакопления.КонтрольныеОбороты';resources=@('Количество')})}
    if ($result.data.coverage -ne 'partial' -or ($result.data.sections.status -join ',') -ne 'ok,empty,denied,unsupported' -or
        $result.data.sections[2].ContainsKey('groups')) {throw "Mixed register visibility: $($result.error) $($result.data.sections.status)"}
    Write-Output 'One document: empty, denied, unsupported'
    # Verify the actual platform refusal independently. A generic error alone is inconclusive.
    try {
        $null = Find-DiagnosticSchedule $con
        throw 'The schedule lookup was not denied'
    } catch {
        if ($_.Exception.GetBaseException().Message -notmatch 'Нарушение прав доступа|Access violation|Access denied') {throw}
    }
}
$result = Read-DiagnosticResult 'get_background_jobs' @{scheduled_id=$scheduleId
    start='2026-12-30T00:00:00';end='2027-01-01T00:00:00'}
if ($result.data.coverage -eq 'complete' -or $result.data.sections[1].status -ne 'not_checked' -or
    ($AccessCases -and $result.data.sections[0].reason -ne 'schedule_read_failed')) {
    throw 'Expected limited schedule visibility'
}
Write-Output "Limited schedule and history $($result.data.sections.status -join ',')"
