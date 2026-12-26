# Два непроведённых документа и отдельный читатель в заведомо одноразовой учебной копии.
param(
    [Parameter(Mandatory)][string]$Epf,
    [switch]$ReaderTransaction,
    [ValidateSet(1200,6500)][int]$HoldMs = 6500
)
$ErrorActionPreference = 'Stop'
$root = (Resolve-Path "$PSScriptRoot/../.local").Path
$work = Join-Path $root ('references-data-' + [guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory $work
foreach ($key in 'qa1','qa2') {
    $dir = New-Item -ItemType Directory (Join-Path $work $key)
    $copy = Join-Path $dir.FullName '1Cv8.1CD'
    Copy-Item -LiteralPath "$root/core-check/db83/1Cv8.1CD" -Destination $copy
    if ((Get-FileHash -LiteralPath $copy).Hash -ne '45b004dfb50c7f4c9ffcaa6d8ffab48d6230ca5fe26decf8564fc64625adb01a') {
        throw 'Unexpected demo fixture'
    }
}
Copy-Item -LiteralPath $Epf -Destination "$work/MCPToolkit.epf"
Write-Output "Stand $work"
. "$PSScriptRoot/reference_data_read.ps1" -Fixture $work

function Set-ReferenceField($instance, [string]$name, $value) {
    $null = $instance.GetType().InvokeMember($name, 'SetProperty', $null, $instance, (,$value))
}
function Get-ReceiptCount {
    $check = Invoke-ReferenceRead 'execute_query' @{
        query='ВЫБРАТЬ КОЛИЧЕСТВО(*) КАК ЧислоДокументов ИЗ Документ.ПриходнаяНакладная КАК Т'
    }
    return $check.data[0].ЧислоДокументов
}
function Add-TestReceipt {
    $receipt = Invoke-ReferenceMethod $manager 'СоздатьДокумент'
    Set-ReferenceField $receipt 'Дата' ([datetime]'2025-01-15T12:00:00')
    $row = Invoke-ReferenceMethod (Get-ReferenceProperty $receipt 'СписокНоменклатуры') 'Добавить'
    Set-ReferenceField $row 'Номенклатура' $item
    Set-ReferenceField $row 'Количество' 1
    Set-ReferenceField $row 'Цена' 1
    Set-ReferenceField $row 'Сумма' 1
    Set-ReferenceField $receipt 'СуммаПоДокументу' 1
    $null = Invoke-ReferenceMethod $receipt 'Записать'
    if (Get-ReferenceProperty $receipt 'Проведен') { throw 'Unexpected posting' }
}
function Assert-ReferenceLimit([int]$count, [int]$limit) {
    $watch = [Diagnostics.Stopwatch]::StartNew()
    $data = Find-ReferenceRows $limit
    $watch.Stop()
    $expected = [math]::Min($count, $limit)
    $state = if ($count) { 'found' } else { 'empty' }
    $coverage = if ($count -gt $limit) { 'partial' } else { 'complete' }
    Write-Output ("real count={0} limit={1} hits={2} state={3} coverage={4} truncated={5} ms={6}" -f
        $count,$limit,$data.total_hits,$data.sections[0].status,$data.coverage,$data.truncated,
        [math]::Round($watch.Elapsed.TotalMilliseconds,1))
    if ($data.candidates_succeeded -ne 1 -or $data.candidates_checked -ne 1 -or
        $data.sections[0].status -ne $state -or $data.total_hits -ne $expected -or
        $data.coverage -ne $coverage -or $data.truncated -ne ($count -gt $limit)) {
        throw 'Incorrect reference coverage'
    }
    foreach ($hit in $data.hits) {
        if ($hit.found_in_meta -ne 'Документ.ПриходнаяНакладная' -or
            $hit.path -ne 'СписокНоменклатуры.Номенклатура') { throw 'Unexpected field' }
    }
}

$meta = Get-ReferenceProperty $con 'Метаданные'
foreach ($collection in 'ПодпискиНаСобытия','РегламентныеЗадания') {
    $objects = Get-ReferenceProperty $meta $collection
    if ((Invoke-ReferenceMethod $objects 'Количество') -ne 0) { throw 'Expected no background work or subscriptions' }
}
if ((Get-ReceiptCount) -ne 0) { throw 'Expected empty receipt journal' }
$manager = Get-ReferenceProperty (Get-ReferenceProperty $con 'Документы') 'ПриходнаяНакладная'
$catalog = Get-ReferenceProperty (Get-ReferenceProperty $con 'Справочники') 'Номенклатура'
$item = Invoke-ReferenceMethod $catalog 'НайтиПоКоду' (,$itemCode.ToString())
if ((Invoke-ReferenceMethod $con 'XMLСтрока' (,$item)) -ne $target.УникальныйИдентификатор) { throw 'Unexpected item' }
Assert-ReferenceLimit 0 1

$reader = Start-Job -ArgumentList $PSScriptRoot,$work,$ReaderTransaction.IsPresent,$HoldMs -ScriptBlock {
    param($scripts,$work,$readerTx,$hold)
    $ErrorActionPreference = 'Stop'
    . "$scripts/reference_data_read.ps1" -Fixture $work
    $null = New-Item -ItemType File "$work/ready"
    for ($i=0; $i -lt 500 -and !(Test-Path "$work/read"); $i++) { Start-Sleep -Milliseconds 50 }
    if (!(Test-Path "$work/read")) { throw 'No signal' }
    if ($readerTx) {
        $opening = [Diagnostics.Stopwatch]::StartNew()
        $null = Invoke-ReferenceMethod $con 'НачатьТранзакцию'
        Write-Output ("Begin reader transaction ms=" + $opening.ElapsedMilliseconds)
    }
    try {
        $null = New-Item -ItemType File "$work/reading"
        $watch = [Diagnostics.Stopwatch]::StartNew()
        $data = Find-ReferenceRows 20 -All
        $watch.Stop()
    } finally {
        if ($readerTx) { $null = Invoke-ReferenceMethod $con 'ОтменитьТранзакцию' }
    }
    Write-Output ("reader ms={0} candidates={1} attempts={2} skipped={3} states={4} coverage={5} timeout={6} warnings={7}" -f
        [math]::Round($watch.Elapsed.TotalMilliseconds,1),$data.candidates_discovered,$data.candidates_checked,
        $data.candidates_not_checked,($data.sections.status -join ','),$data.coverage,$data.timeout_exceeded,($data.warnings -join ','))
    if ($data.candidates_discovered -ne 2 -or $data.total_hits -ne 0 -or
        $data.candidates_denied -ne 0 -or $data.candidates_failed -ne 0) { throw 'Unexpected reader result' }
    if ($readerTx -and $watch.ElapsedMilliseconds -lt ($hold - 100)) { throw 'Expected lock wait during search' }
    if ($readerTx -and $hold -gt 5000) {
        if (!$data.timeout_exceeded -or 'timeout' -notin $data.warnings -or $data.coverage -ne 'partial' -or
            $data.candidates_checked -ne 1 -or $data.candidates_succeeded -ne 1 -or
            $data.candidates_not_checked -ne 1 -or $data.sections[0].status -ne 'empty') {
            throw 'Second candidate must not start after timeout'
        }
    } elseif ($data.timeout_exceeded -or $data.coverage -ne 'complete' -or $data.candidates_checked -ne 2 -or
        $data.candidates_not_checked -ne 0 -or $data.candidates_succeeded -ne 2) {
        throw 'Expected both candidates to finish'
    }
    $null = New-Item -ItemType File "$work/done"
}
try {
    for ($i=0; $i -lt 300 -and !(Test-Path "$work/ready") -and $reader.State -ne 'Failed'; $i++) { Start-Sleep -Milliseconds 100 }
    if (!(Test-Path "$work/ready")) { Receive-Job $reader; throw 'No reader' }
    $null = Invoke-ReferenceMethod $con 'НачатьТранзакцию'
    try {
        Add-TestReceipt
        Assert-ReferenceLimit 1 1
        Add-TestReceipt
        Assert-ReferenceLimit 2 1
        Assert-ReferenceLimit 2 2
        if ((Get-ReceiptCount) -ne 2) { throw 'Unexpected document count' }
        $null = New-Item -ItemType File "$work/read"
        for ($i=0; $i -lt 200 -and !(Test-Path "$work/reading"); $i++) { Start-Sleep -Milliseconds 20 }
        if (!(Test-Path "$work/reading")) { throw 'Reader failed to start' }
        Start-Sleep -Milliseconds $HoldMs
        Write-Output ("Completed before rollback: " + (Test-Path "$work/done"))
    } finally {
        $null = Invoke-ReferenceMethod $con 'ОтменитьТранзакцию'
    }
    if (!(Wait-Job $reader -Timeout 30)) { throw 'Reader timeout' }
    Receive-Job $reader
    if ((Get-ReceiptCount) -ne 0) { throw 'Rollback failed' }
    Assert-ReferenceLimit 0 1
    Write-Output 'PASS: rollback restored empty receipt journal'
} finally {
    Remove-Job $reader -Force
}
