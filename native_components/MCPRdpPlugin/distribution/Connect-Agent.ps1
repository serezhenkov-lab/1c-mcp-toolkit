[CmdletBinding()]
param(
    [ValidateSet('Prepare','Connect','Register')][string]$Action='Connect',
    [string]$Folder,
    [string]$InstallRoot='C:\1C\tools\ai\mcp\1c-mcp-toolkit',
    [string]$Terminal,
    [string]$Fingerprint,
    [string]$Target
)
$ErrorActionPreference='Stop'
Set-StrictMode -Version Latest
function Get-PublicID([string]$Text) {
    $sha=[Security.Cryptography.SHA256]::Create()
    try { [BitConverter]::ToString($sha.ComputeHash([Convert]::FromBase64String($Text))).Replace('-','').ToLowerInvariant() }
    finally { $sha.Dispose() }
}
function Get-Digest([string]$Path) {
    if ((Get-Item -LiteralPath $Path -Force).Attributes -band [IO.FileAttributes]::ReparsePoint) { throw 'Недопустимая ссылка' }
    (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}
function New-Exchange([string]$Base) {
    foreach($path in @($Base,"$Base\Out","$Base\In")){
        $null=[IO.Directory]::CreateDirectory($path)
        if ((Get-Item -LiteralPath $path -Force).Attributes -band [IO.FileAttributes]::ReparsePoint) {throw 'Ссылка в каталоге обмена'}
    }
    [ordered]@{send="$Base\Out";receive="$Base\In"}
}
function Get-StandardAccess {
    @('list','upload','download','list_1c','start_1c','ensure_toolkit','list_tasks','run_task','list_processes','stop_process')
}
function Confirm-Pair([string]$PeerFile,[string]$Public,[string]$Expected,[string[]]$Options) {
    if (!$Expected -or (Get-PublicID $Public) -ne $Expected) { throw 'Отпечатки не совпали' }
    if(Test-Path -LiteralPath $PeerFile){
        $existing=Get-Content -LiteralPath $PeerFile -Raw -Encoding UTF8 | ConvertFrom-Json
        if($existing.certificate -cne $Public){throw 'Уже привязан другой сертификат. Замена запрещена.'}
    } else {
        & $bin @Options -trust $Public -fingerprint $Expected
        if($LASTEXITCODE){throw 'Ошибка привязки'}
    }
}
function Write-Settings([string]$Path,[string]$Text) {
    $temp=$Path+'.'+[guid]::NewGuid().ToString('N')
    try {
        [IO.File]::WriteAllText($temp,$Text,[Text.UTF8Encoding]::new($false))
        if(Test-Path -LiteralPath $Path){
            $null=Get-Digest $Path
            $backup=$temp+'.previous'
            [IO.File]::Replace($temp,$Path,$backup)
            Write-Host "Предыдущие настройки: $backup"
        }else{[IO.File]::Move($temp,$Path)}
    }finally{if(Test-Path -LiteralPath $temp){[IO.File]::Delete($temp)}}
}
function Set-Computer {
    if(!$Folder){throw 'Укажите папку обмена открытыми сертификатами'}
    $bin="$InstallRoot\Agent\toolkit-agent.exe"
    $meta=Get-Content -LiteralPath "$InstallRoot\installation.json" -Raw -Encoding UTF8|ConvertFrom-Json
    $package=$meta.release_update
    if($package.archive -cnotmatch '^Toolkit-RDP-\d{2}\.[A-Z]\d{2}\.[A-Z]\d{2}-[0-9a-f]{16}-win-x64\.zip$'){throw 'Нужен штатный комплект'}
    $zip=Join-Path "$PSScriptRoot\.." $package.archive
    if(!(Test-Path -LiteralPath $zip)){$zip=Join-Path "$PSScriptRoot\..\..\..\build" $package.archive}
    if((Get-Digest $zip) -ne $package.sha256){throw 'Неверный архив'}
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $kit=[IO.Compression.ZipFile]::OpenRead($zip)
    try {
        $reader=[IO.StreamReader]::new($kit.GetEntry('SHA256SUMS').Open())
        try{$lines=$reader.ReadToEnd() -split '\r?\n'}finally{$reader.Dispose()}
        $epf=$meta.epf_update.versioned_file
        if($epf -cnotmatch '^MCPToolkit__\d{2}_[A-Z]\d{2}_[A-Z]\d{2}\.epf$'){throw 'Неверная версия EPF'}
        foreach($pair in @(@('Agent/toolkit-agent.exe',$bin),@('Agent/Setup.ps1',"$InstallRoot\Agent\Setup.ps1"),@("Terminal/$epf","$InstallRoot\MCP_Toolkit.epf"),@('PC/toolkit-proxy.exe',"$InstallRoot\toolkit-proxy.exe"))){
            if($lines -notcontains ((Get-Digest $pair[1])+'  '+$pair[0])){throw "Несовместимый файл $($pair[0])"}
        }
    }finally{$kit.Dispose()}
    $identity=& $bin -pc -init
    if($LASTEXITCODE){throw 'Нет удостоверения ПК'}
    $cert=$identity[-1]
    if($Action -eq 'Prepare'){
        if($Target -and $Target -cnotmatch '^[0-9a-f]{64}$'){throw 'Неверный идентификатор базы'}
        $null=New-Item -ItemType Directory -Path $Folder
        foreach($name in 'Setup.ps1','toolkit-agent.exe'){[IO.File]::Copy("$InstallRoot\Agent\$name","$Folder\$name")}
        [IO.File]::Copy("$InstallRoot\MCP_Toolkit.epf","$Folder\Toolkit.epf")

        $invite=@{certificate=$cert;target=$Target;kit=$package.kit;agent=(Get-Digest $bin);setup=(Get-Digest "$Folder\Setup.ps1");epf=(Get-Digest "$Folder\Toolkit.epf")}
        [IO.File]::WriteAllText("$Folder\invitation.json",($invite|ConvertTo-Json))
        $script=[IO.File]::ReadAllText($PSCommandPath).Replace('__INVITE_'+'SHA256__',(Get-Digest "$Folder\invitation.json"))
        [IO.File]::WriteAllText("$Folder\Connect-Agent.ps1",$script,[Text.UTF8Encoding]::new($true))
        Write-Host "ПК SHA-256 $(Get-PublicID $cert)"
        Write-Host "Сценарий SHA-256 $(Get-Digest "$Folder\Connect-Agent.ps1")"
        return
    }
    if($Terminal -cnotmatch '^[a-z][a-z0-9_-]{0,31}$'){throw 'Укажите псевдоним терминала'}
    $profilePC=Join-Path $env:LOCALAPPDATA '1C-MCP-Toolkit-RDP-PC'
    $public=[IO.File]::ReadAllText("$Folder\terminal-public.txt").Trim()
    $conf="$InstallRoot\config.json"
    $original=[IO.File]::ReadAllText($conf)
    $parse=@{}
    if((Get-Command ConvertFrom-Json).Parameters.ContainsKey('DateKind')){$parse.DateKind='String'}
    $cfg=$original|ConvertFrom-Json @parse
    if(!$cfg.rdp_dvc){throw 'Включите канал RDP при установке GoProxy'}
    if(!$cfg.PSObject.Properties['rdp_agent']){$cfg|Add-Member -NotePropertyName rdp_agent -NotePropertyValue ([pscustomobject]@{})}
    $options=[ordered]@{access_mode='standard';allow=@(Get-StandardAccess);roots=(New-Exchange "$env:LOCALAPPDATA\Toolkit-Exchange-$Terminal")}
    $old=$cfg.rdp_agent.PSObject.Properties[$Terminal]
    if($old){
        if(($old.Value|ConvertTo-Json -Depth 20 -Compress) -ceq ($options|ConvertTo-Json -Depth 20 -Compress)){
            Confirm-Pair "$profilePC\peer-$Terminal.json" $public $Fingerprint @('-pc','-peer',$Terminal)
            Write-Host 'Подключение уже настроено'
            return
        }
        if($old.Value.access_mode -ne 'observe' -or @($old.Value.allow).Count -ne 0 -or @($old.Value.PSObject.Properties|Where-Object {$_.Name -notin @('access_mode','allow')}).Count){throw 'Сохранены индивидуальные настройки ПК. Автозамена запрещена.'}
    }
    $cfg.rdp_agent|Add-Member -NotePropertyName $Terminal -NotePropertyValue $options -Force
    Confirm-Pair "$profilePC\peer-$Terminal.json" $public $Fingerprint @('-pc','-peer',$Terminal)
    if([IO.File]::ReadAllText($conf) -cne $original){throw 'Настройки изменились параллельно'}
    Write-Settings $conf ($cfg|ConvertTo-Json -Depth 70)
    Write-Host 'Пара настроена. Один раз перезапустите GoProxy для применения.'
}

function Select-One([object[]]$Rows,[string]$Label){
    if(!$Rows.Count){throw "Не найдено: $Label"}
    if($Rows.Count -eq 1){return $Rows[0]}
    for($i=0;$i -lt $Rows.Count;$i++){Write-Host "$($i+1). $($Rows[$i].name)"}
    $n=Read-Host "$Label (номер)"
    if($n -notmatch '^[1-9][0-9]{0,3}$' -or [int]$n -gt $Rows.Count){throw 'Выбор отменён'}
    $Rows[([int]$n-1)]
}
function Set-Terminal {
    if([int](Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion').CurrentBuildNumber -lt 10240){throw 'Требуется Windows 10 / Windows Server 2016 или новее'}
    $invitation="$PSScriptRoot\invitation.json"
    if((Get-Digest $invitation) -cne '__INVITE_SHA256__'){throw 'Запустите сценарий из подготовленного комплекта'}
    $inv=Get-Content -LiteralPath $invitation -Raw -Encoding UTF8|ConvertFrom-Json
    $bin="$PSScriptRoot\toolkit-agent.exe"
    if((Get-Digest $bin) -ne $inv.agent -or (Get-Digest "$PSScriptRoot\Setup.ps1") -ne $inv.setup -or (Get-Digest "$PSScriptRoot\Toolkit.epf") -ne $inv.epf){throw 'Комплект изменён'}
    $dir="$env:LOCALAPPDATA\1C-MCP-Toolkit-RDP-Agent"
    $policy="$dir\policy.json"
    $fp=Get-PublicID $inv.certificate
    Write-Host "ПК SHA-256 $fp" -ForegroundColor Yellow
    $sessionId=(Get-Process -Id $PID).SessionId
    if(Get-Process -Name toolkit-agent -ErrorAction SilentlyContinue|Where-Object {$_.SessionId -eq $sessionId -and $_.Path -notlike '*\RDP-Dev\*'}){throw 'Выберите Выход у Toolkit RDP в трее и повторите запуск'}
    $encoding=[Console]::OutputEncoding
    try{
        [Console]::OutputEncoding=[Text.UTF8Encoding]::new($false)
        $json=& $bin -local-targets
        if($LASTEXITCODE){throw 'Ошибка чтения списка баз'}
    }finally{[Console]::OutputEncoding=$encoding}
    $rows=@(($json|ConvertFrom-Json)|Where-Object {$_ -and (!$inv.target -or $_.target -ceq $inv.target)})
    $db=Select-One $rows 'Изолированная тестовая база 1С'
    if($db.target -cnotmatch '^[0-9a-f]{64}$'){throw 'Нет идентификатора базы'}
    $oldHash=$null
    $platform=$null
    if(Test-Path -LiteralPath $policy){
        $oldHash=Get-Digest $policy
        $old=Get-Content -LiteralPath $policy -Raw -Encoding UTF8|ConvertFrom-Json
        if($old.PSObject.Properties['reports'] -or $old.PSObject.Properties['isolated_lab']){throw 'Сохранены индивидуальные настройки'}
        if($old.PSObject.Properties['launch']){
            if(!$old.launch.test_only -or ($old.launch.targets -join ',') -cne $db.target -or @($old.launch.platforms).Count -ne 1 -or $old.launch.PSObject.Properties['debug']){throw 'Настройки запуска отличаются от выбранной базы'}
            $platform=$old.launch.platforms[0]
            if($platform.path -notlike '*\bin\1cv8.exe' -or (Get-Digest $platform.path) -ne $platform.sha256){throw 'Изменилась платформа 1С'}
        }
    }
    if(!$platform){
        $choices=@(Get-ChildItem -Path "$env:ProgramFiles\1cv8\*\bin\1cv8.exe" -File|Sort-Object FullName -Descending|ForEach-Object {[pscustomobject]@{name=$_.FullName}})
        $path=(Select-One $choices 'Платформа 1С').name
        $platform=@{path=$path;sha256=(Get-Digest $path)}
    }
    Write-Host "База: $($db.name). Платформа: $($platform.path)"
    Write-Host 'Разрешить этому ПК обмен через Toolkit-Exchange, запуск тестовой 1С, Конфигуратора и Toolkit, встроенные отчёты, управление своими запусками и снимки экрана.'
    Write-Host 'Прежние настройки доступа будут заменены с резервной копией. Автозагрузка не меняется.'
    if((Read-Host 'Сверьте полный отпечаток с ПК и базу. Для согласия введите последние 8 знаков отпечатка ПК') -ne $fp.Substring(56)){throw 'Отменено'}
    $installed=& "$PSScriptRoot\Setup.ps1" Install
    if(!$installed.Installed -or $installed.Side -ne 'Agent' -or $installed.Version -cne $inv.kit){throw 'Проверьте установку агента'}
    $bin="$($installed.Directory)\toolkit-agent.exe"
    if((Get-Digest $bin) -ne $inv.agent){throw 'Установленная копия отличается'}
    $null=& $bin -check
    if($LASTEXITCODE){throw 'Проверьте незавершённые операции'}
    $identity=& $bin -init
    if($LASTEXITCODE){throw 'Нет удостоверения терминала'}
    $terminalID=Get-PublicID $identity[-1]
    $roots=New-Exchange "$env:LOCALAPPDATA\Toolkit-Exchange"
    $trusted="$env:LOCALAPPDATA\1C-MCP-Toolkit\RDP\Trusted\$($installed.Version)"
    $null=[IO.Directory]::CreateDirectory($trusted)
    $epf="$trusted\Toolkit.epf"
    if(!(Test-Path -LiteralPath $epf)){[IO.File]::Copy("$PSScriptRoot\Toolkit.epf",$epf)}
    if((Get-Digest $epf) -ne $inv.epf){throw 'Обработка отличается от комплекта'}
    $settings=@{access_mode='standard';allow=@(Get-StandardAccess);roots=$roots;launch=@{test_only=$true;targets=@($db.target);platforms=@($platform);toolkit=@{path=$epf;sha256=$inv.epf}}}
    $sample="$($roots.send)\agent-check.xml"
    if(!(Test-Path -LiteralPath $sample)){
        $writer=[IO.File]::Open($sample,'CreateNew','Write','None')
        try{$bytes=[Text.Encoding]::ASCII.GetBytes('<check source="terminal"/>');$writer.Write($bytes,0,$bytes.Length)}finally{$writer.Dispose()}
    }
    Confirm-Pair "$dir\peer-pc.json" $inv.certificate $fp @()
    if(Test-Path -LiteralPath $policy){
        if((Get-Digest $policy) -ne $oldHash){throw 'Настройки изменились параллельно'}
    }elseif($oldHash){throw 'Настройки удалены параллельно'}
    Write-Settings "$PSScriptRoot\terminal-public.txt" $identity[-1]
    Write-Settings $policy ($settings|ConvertTo-Json -Depth 10)
    $agent=Start-Process -FilePath $bin -ArgumentList '--tray' -PassThru
    if($agent.WaitForExit(1800)){throw 'Агент завершился. Проверьте журнал и резервную копию.'}
    Write-Host "Терминал SHA-256 $terminalID" -ForegroundColor Yellow
    Write-Host 'Агент запущен. При первой привязке передайте на ПК terminal-public.txt и отдельно сверьте отпечаток.' -ForegroundColor Green
}
# Entry point
if($Action -eq 'Connect'){
    try{Set-Terminal}catch{Write-Host $_.Exception.Message -ForegroundColor Red;throw}
    finally{$null=Read-Host 'Enter закрывает только окно настройки'}
}else{Set-Computer}
