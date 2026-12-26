# Только тестовый терминал для TestAdmissionDVC1C. Один процесс на исполняющий объект.
param([Parameter(Mandatory)][ValidateSet('qa1','qa2')][string]$Database)
$ErrorActionPreference = 'Stop'
[Console]::InputEncoding = [Text.UTF8Encoding]::new($false)
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
if ($env:TOOLKIT_ADMISSION_1C -ne '1') { throw 'Explicit stand opt-in required' }
$root = (Resolve-Path "$PSScriptRoot/../.local").Path
$work = Join-Path $root ('admission-1c-' + [guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory $work
foreach ($key in 'qa1','qa2') {
    $dir = New-Item -ItemType Directory (Join-Path $work $key)
    $copy = Join-Path $dir.FullName '1Cv8.1CD'
    Copy-Item -LiteralPath "$root/core-check/db83/1Cv8.1CD" -Destination $copy
    if ((Get-FileHash -LiteralPath $copy).Hash -ne '45b004dfb50c7f4c9ffcaa6d8ffab48d6230ca5fe26decf8564fc64625adb01a') {
        throw 'Unexpected demo fixture'
    }
}
$epf = Join-Path $work 'MCPToolkit.epf'
Copy-Item -LiteralPath "$root/task084/epf-verified/MCPToolkit.epf" -Destination $epf
if ((Get-FileHash -LiteralPath $epf).Hash -ne 'd9d0a562281fcf71574fad83a2a85f43002a0257697dfd03c8827103fc0848e1') {
    throw 'Unexpected test EPF'
}
. "$PSScriptRoot/channel_preflight.ps1" -Stand $work > $null
function Open-AdmissionConnection {
    $session = [TestStand]::Open((Join-Path $work $Database),'MVPTester')
    $users = Read-TestProperty $session 'ПользователиИнформационнойБазы'
    $current = Read-TestProperty $users 'ТекущийПользователь' 'InvokeMethod'
    $warning = Read-TestProperty (Read-TestProperty $current 'ЗащитаОтОпасныхДействий') 'ПредупреждатьОбОпасныхДействиях'
    if ((Read-TestProperty $current 'Имя') -ne 'MVPTester' -or $warning -ne $false) { throw 'Unexpected account' }
    return ,$session
}

function Invoke-AdmissionMethod($instance,[string]$name,[object[]]$arguments) {
    return ,$instance.GetType().InvokeMember($name,'InvokeMethod',$null,$instance,$arguments)
}
function Send-AdmissionEvent([hashtable]$event) {
    [Console]::WriteLine(($event | ConvertTo-Json -Depth 12 -Compress))
}
$connection = Open-AdmissionConnection
$external = Read-TestProperty $connection 'ВнешниеОбработки'
$processor = Invoke-AdmissionMethod $external 'Создать' @($epf.ToString(),$true)
$digits = (0..9 | ForEach-Object { "ВЫБРАТЬ $_ КАК Н" }) -join ' ОБЪЕДИНИТЬ ВСЕ '
$sources = (1..7 | ForEach-Object { "($digits) КАК Т$_" }) -join ', '
$query = "ВЫБРАТЬ СУММА(Т1.Н + Т7.Н) КАК Ответ ИЗ $sources"
$keys = @{active=[guid]::NewGuid().ToString('N'); expired=[guid]::NewGuid().ToString('N')}
$scripts = @{}
foreach ($slot in $keys.Keys) {
    $scripts[$slot] = @"
Значение = ХранилищеОбщихНастроек.Загрузить("QA085", "$($keys[$slot])");
ХранилищеОбщихНастроек.Сохранить("QA085", "$($keys[$slot])", ?(Значение = Неопределено, 1, Значение + 1));
Запрос = Новый Запрос("$query");
Выборка = Запрос.Выполнить().Выбрать();
Выборка.Следующий();
Результат = Выборка.Ответ;
"@
}
$reader = Open-AdmissionConnection
$storage = Read-TestProperty $reader 'ХранилищеОбщихНастроек'
$counts = @{}
Send-AdmissionEvent @{kind='ready'; database=$Database; scripts=$scripts}
while ($null -ne ($line = [Console]::ReadLine())) {
    if ($line -eq 'counts') {
        $persisted = @{}
        foreach ($slot in $keys.Keys) {
            $persisted[$slot] = [int](Invoke-AdmissionMethod $storage 'Загрузить' @('QA085',$keys[$slot]))
        }
        Send-AdmissionEvent @{kind='counts'; calls=$counts; persisted=$persisted}
        continue
    }
    $job = $line | ConvertFrom-Json -AsHashtable
    if ($job.id -notmatch '^[0-9a-f-]{36}$') { throw 'Invalid test command id' }
    if ($job.tool -ceq 'execute_code' -and $job.params.execution_context -ceq 'server') {
        # Запускаются исключительно две собственные строки из этого файла.
        $match = @($scripts.Values | Where-Object { [string]::Equals($_,$job.params.code,[StringComparison]::Ordinal) })
        if ($match.Count -ne 1) { throw 'Unexpected test code' }
        $job.params = @{code=$match[0]; execution_context='server'}
    } elseif ($job.tool -ceq 'execute_query' -and $job.params.query -ceq 'ВЫБРАТЬ 85 КАК Ответ' -and
        $job.params.params.Count -eq 0) {
        $job.params.query = 'ВЫБРАТЬ 85 КАК Ответ'
    } else {
        throw 'Unexpected test command'
    }
    $json = $job | ConvertTo-Json -Compress -Depth 12
    $cmd = Invoke-AdmissionMethod $processor 'ПрочитатьJSON2' (,$json.ToString())
    $counts[$job.id] = 1 + [int]$counts[$job.id]
    $start = [DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds()
    Send-AdmissionEvent @{kind='enter'; id=$job.id; start=$start}
    $answer = Invoke-AdmissionMethod $processor 'ВыполнитьКомандуНаСервере' (,$cmd)
    $end = [DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds()
    $body = (Invoke-AdmissionMethod $processor 'ЗаписатьJSON2' (,$answer)) | ConvertFrom-Json -AsHashtable
    $body.id = $job.id
    Send-AdmissionEvent @{kind='result'; body=$body; end=$end}
}
