# Windows PowerShell x64. Only the fresh copy started here may be interrupted.
param(
    [Parameter(Mandatory)][ValidateSet('dialog','saved','missing','early','disk','idle')][string]$Case,
    [Parameter(Mandatory)][ValidateSet('Start','Inspect','Resume','Finish','Confirm')][string]$Step,
    [switch]$AllowTestClientStop,
    [switch]$AllowToolkitDrive,
    [switch]$BenchOnly,
    [string]$BatchId
)
$ErrorActionPreference='Stop'
Set-StrictMode -Version Latest
if ($env:TEMP.StartsWith('\\')) { throw 'Local test disk required' }
if ($AllowToolkitDrive) {
    if ($PSScriptRoot -notmatch '^\\\\tsclient\\T\\Terminal$') {throw 'Expected the dedicated T:\Terminal folder'}
} elseif ($PSScriptRoot.StartsWith('\\')) {throw 'Use a local copy without drive redirection'}
if ($Case -eq 'disk' -and (!$AllowToolkitDrive -or $Step -notin 'Start','Inspect','Finish')) {throw 'Disk test requires T and a live form'}
if ($BenchOnly -and ($Case -ne 'idle' -or $BatchId)) {throw 'Only an independent measurement supports BenchOnly'}
if ($MyInvocation.MyCommand.Name -eq 'idle-confirm.ps1' -and $Step -ne 'Confirm') {throw 'Confirmation only'}
if ($Step -eq 'Confirm' -and (!$BenchOnly -or !$AllowToolkitDrive -or $AllowTestClientStop -or $BatchId)) {
    throw 'Only an uninterrupted standalone idle benchmark can be confirmed'
}
$manifest=Get-Content -Raw -LiteralPath "$PSScriptRoot\manifest.json" | ConvertFrom-Json
if ($Case -eq 'idle') {
    if (!$AllowToolkitDrive -or $Step -notin 'Start','Confirm') {throw 'Idle series requires Start or Confirm and T'}
    $series="$PSScriptRoot\exchange\series092"
    if ($BenchOnly) { $series+='-bench' }
    $key=[IO.File]::ReadAllText("$series\pc-ready")
    if ($key -cnotmatch '^[0-9a-f]{32}$') {throw 'Start a fresh idle series on the PC first'}
    $channel='test092-' + $key.Substring(0,12)
} else {
    $trial=$manifest.trials.$Case
    $key=$trial.key
    $channel=$trial.channel
    if ($key -cnotmatch '^[0-9a-f]{32}$' -or $channel -cne "test084-$($key.Substring(0,12))-$Case") { throw 'Unexpected trial' }
}
$work=Join-Path $env:TEMP "ToolkitRdp-$key"
if ($BatchId) {
    if (!$AllowToolkitDrive -or $BatchId -cnotmatch '^[0-9a-f]{32}$' -or $Step -ne 'Start' -or $Case -eq 'early') {
        throw 'Batch requires a new terminal trial'
    }
    $batch=Join-Path $env:TEMP "ToolkitBatch-$BatchId"
    if ([IO.File]::ReadAllText("$batch\batch.id") -cne $BatchId -or
        [IO.File]::ReadAllText("$PSScriptRoot\exchange\series092\pc-ready") -cne $BatchId) {
        throw 'Wrong coordinated trial'
    }
}
$exe=Join-Path $env:ProgramFiles '1cv8\8.3.27.2325\bin\1cv8c.exe'
if (!(Test-Path -LiteralPath $exe -PathType Leaf)) { $exe=Join-Path $env:ProgramFiles '1cv8\8.3.27.2342\bin\1cv8c.exe' }
if (!(Test-Path -LiteralPath $exe -PathType Leaf)) { throw 'Expected 8.3.27.2325 or 8.3.27.2342 x64' }
Add-Type @'
using System;
using System.Runtime.InteropServices;
public static class TrialSession {
    [StructLayout(LayoutKind.Sequential, CharSet=CharSet.Unicode)]
    private struct Resource {
        public uint Scope, Type, Display, Usage;
        public string Local, Remote, Comment, Provider;
    }
    [DllImport("mpr.dll", CharSet=CharSet.Unicode)]
    private static extern int WNetGetProviderName(uint type, System.Text.StringBuilder name, ref int length);
    [DllImport("mpr.dll", CharSet=CharSet.Unicode)]
    private static extern int WNetOpenEnum(uint scope,uint type,uint usage,ref Resource source,out IntPtr handle);
    [DllImport("mpr.dll", CharSet=CharSet.Unicode)]
    private static extern int WNetEnumResource(IntPtr handle,ref int count,IntPtr buffer,ref int bytes);
    [DllImport("mpr.dll")] private static extern int WNetCloseEnum(IntPtr handle);
    public static bool OnlyToolkitDrive() {
        // WNNC_NET_TERMSRV, never enumerate the global network or mapped local volumes.
        int length=512;
        var provider=new System.Text.StringBuilder(length);
        if(WNetGetProviderName(0x00360000,provider,ref length)!=0 || provider.Length==0) return false;
        var source=new Resource { Scope=2, Type=1, Display=2, Usage=2,
            Remote=@"\\tsclient", Provider=provider.ToString() };
        IntPtr handle;
        if(WNetOpenEnum(2,1,0,ref source,out handle)!=0) return false;
        IntPtr memory=IntPtr.Zero;
        try {
            memory=Marshal.AllocHGlobal(65536);
            bool found=false;
            while(true){
                int count=1, size=65536;
                int status=WNetEnumResource(handle,ref count,memory,ref size);
                if(status==259) return found; // ERROR_NO_MORE_ITEMS
                if(status!=0 || count!=1) return false;
                var item=(Resource)Marshal.PtrToStructure(memory,typeof(Resource));
                if(found || item.Type!=1 || item.Remote==null ||
                   !String.Equals(item.Remote.TrimEnd('\\'),@"\\tsclient\T",StringComparison.OrdinalIgnoreCase))
                    throw new Exception("Unexpected redirected drive");
                found=true;
            }
        } finally {
            if(memory!=IntPtr.Zero) Marshal.FreeHGlobal(memory);
            WNetCloseEnum(handle);
        }
    }
    [DllImport("Wtsapi32.dll", EntryPoint="WTSQuerySessionInformationW")]
    private static extern bool Query(IntPtr server, int session, int info, out IntPtr buf, out int size);
    [DllImport("Wtsapi32.dll")] private static extern void WTSFreeMemory(IntPtr buf);
    public static int State(int info) {
        IntPtr ptr; int size;
        if(!Query(IntPtr.Zero, -1, info, out ptr, out size)) throw new Exception("No WTS session");
        try { return info == 16 ? Marshal.ReadInt16(ptr) : Marshal.ReadInt32(ptr); }
        finally { WTSFreeMemory(ptr); }
    }
}
'@
function Test-TrialSession {
    if ([TrialSession]::State(16) -ne 2 -or [TrialSession]::State(8) -ne 0) {throw 'Active RDP session required'}
    $clock=[Diagnostics.Stopwatch]::StartNew()
    if ($AllowToolkitDrive -and [TrialSession]::OnlyToolkitDrive()) {
        Write-Output "T only, WTS enumeration $($clock.ElapsedMilliseconds) ms"
        return
    }
    Write-Output 'Full redirection list unavailable, checking drive letters.'
    foreach ($share in Get-ChildItem -LiteralPath '\\tsclient\' -ErrorAction SilentlyContinue) {
        if (!$AllowToolkitDrive -or $share.Name -ne 'T') {throw 'Unexpected redirected share'}
    }
    foreach ($letter in 65..90) {
        if ($AllowToolkitDrive -and [char]$letter -eq 'T') {continue}
        if ([IO.Directory]::Exists(('\\tsclient\' + [char]$letter + '\'))) { throw 'Disconnect redirected drives' }
    }
    Write-Output "Drive check $($clock.ElapsedMilliseconds) ms"
}
Test-TrialSession

function Wait-BatchCut {
    if (!$BatchId) {return}
    $limit=(Get-Date).AddMinutes(10)
    if ($Case -in 'saved','missing','disk') { $limit=(Get-Date).AddSeconds(110) }
    if ($form.HasExited -or $form.Path -ne $exe -or [TrialSession]::State(8) -ne 0) {throw 'Client unavailable'}
    [IO.File]::WriteAllText("$batch\$Case.ready",$BatchId)
    while ($true) {
        if ($form.HasExited -or (Get-Date) -gt $limit -or [IO.File]::Exists("$work\reply084.flag")) {
            throw 'Missed coordinated interruption. Never repeat the command.'
        }
        if ([TrialSession]::State(8) -eq 4) {
            if (![IO.File]::Exists("$batch\all.ready") -or [IO.File]::ReadAllText("$batch\all.ready") -cne $BatchId) {
                throw 'Disconnected before all test clients were ready'
            }
            if ($Case -in 'saved','disk') {
                [IO.File]::WriteAllText("$work\cutoff084.flag",$BatchId)
            }
            return
        }
        Start-Sleep -Milliseconds 100
    }
}

function Wait-TrialMarker([string]$Name) {
    $end=if ($Name -eq 'finished') {(Get-Date).AddMinutes(45)} else {(Get-Date).AddMinutes(25)}
    do {
        if ($form.HasExited -or (Get-Date) -gt $end -or [TrialSession]::State(8) -ne 0) {
            throw "Unexpected interruption while waiting for $Name"
        }
        if ([IO.File]::Exists("$series\$Name") -and [IO.File]::ReadAllText("$series\$Name") -ceq $key) {return}
        Start-Sleep -Milliseconds 750
    } while ($true)
}

function Test-BenchMarkers([switch]$Finished) {
    $required='pc-ready','form-ready','bench-only','measuring'
    if ($Finished) { $required+='finished' }
    foreach ($mark in $required) {
        if ([IO.File]::ReadAllText("$series\$mark") -cne $key) {throw "Wrong measurement marker: $mark"}
    }
    foreach ($mark in 'cut','cut-seen','batch-ready','resumed','confirmed') {
        if ([IO.File]::Exists("$series\$mark")) {throw 'Interrupted or already confirmed series'}
    }
}

function Test-BenchClient {
    if ($form.HasExited -or $form.Id -ne $clientId -or $form.Path -ne $exe -or
        $form.SessionId -ne [Diagnostics.Process]::GetCurrentProcess().SessionId -or
        [math]::Abs(($form.StartTime.ToUniversalTime() - $started).TotalSeconds) -gt 5) {
        throw 'Expected the original live measurement client in this RDP session'
    }
}

function Confirm-BenchFinish {
    # The original 1C form stays open after the PowerShell watcher times out.
    # Never launch a second client, issue a command or synthesize the Go result.
    foreach ($name in 'trial.id','trial.log','user.txt','1Cv8.1CD','StandUserCheck.epf','Toolkit.epf') {
        $item=Get-Item -LiteralPath "$work\$name"
        if ($item.PSIsContainer -or $item.LinkType -or !$item.Length) {throw 'Original local trial files required'}
    }
    if ([IO.File]::ReadAllText("$work\user.txt").Trim() -ne ([guid]$key).ToString('D')) {
        throw 'Missing original user check'
    }
    $events=@(Get-Content -LiteralPath "$work\trial.log" -Encoding UTF8 |
        Where-Object { $_.Contains(" $channel $key Start ") })
    $user=@($events | Where-Object { $_.Contains(' Start MVPTester warning=off ') })
    $starts=@($events | Where-Object { $_ -match ' Start started pid=\d+$' })
    $bench=@($events | Where-Object { $_.Contains(' Start Отдельный замер без разрыва.') })
    $wait=@($events | Where-Object { $_.Contains(' Start Получена квитанция. Идут три серии, не закрывайте форму.') })
    if ($user.Count -ne 1 -or $starts.Count -ne 1 -or $bench.Count -ne 1 -or $wait.Count -ne 1 -or
        $events.IndexOf($user[0]) -ge $events.IndexOf($starts[0]) -or
        $events.IndexOf($starts[0]) -ge $events.IndexOf($bench[0]) -or
        $events.IndexOf($bench[0]) -ge $events.IndexOf($wait[0]) -or $events[-1] -cne $wait[0]) {
        throw 'Missing original independent benchmark start or already finished'
    }
    $clientId=[int]$starts[0].Split('=')[-1]
    $started=[datetimeoffset]::Parse($starts[0].Split(' ')[0]).UtcDateTime
    $waiting=[datetimeoffset]::Parse($wait[0].Split(' ')[0]).UtcDateTime
    # Older kits have exactly this message without the new timeout suffix.
    $minutes=if ($wait[0].EndsWith(' watcher=45')) {45}
             elseif ($wait[0].EndsWith('не закрывайте форму.')) {25}
             else {throw 'Unknown watcher version'}
    if ($waiting -lt $started -or [datetime]::UtcNow -lt $waiting.AddMinutes($minutes).AddSeconds(5)) {
        throw 'The original watcher has not yet timed out'
    }
    $form=Get-Process -Id $clientId -ErrorAction Stop
    Test-BenchClient
    Test-BenchMarkers
    Write-Output 'Ожидается завершение текущего измерения. Оставьте исходную форму открытой.'
    Wait-TrialMarker 'finished'
    Test-TrialSession
    Test-BenchMarkers -Finished
    Test-BenchClient
    $stream=[IO.File]::Open("$series\confirmed",[IO.FileMode]::CreateNew,[IO.FileAccess]::Write,[IO.FileShare]::None)
    try {
        $bytes=[Text.Encoding]::ASCII.GetBytes($key)
        $stream.Write($bytes,0,$bytes.Length)
    } finally { $stream.Dispose() }
    Write-TrialEvent "Подтверждён конец отдельного замера после таймаута pid=$clientId"
}
function Wait-TrialReconnect {
    $end=(Get-Date).AddMinutes(10)
    while ([TrialSession]::State(8) -ne 4) {
        if ($form.HasExited -or (Get-Date) -gt $end) {throw 'No live disconnect'}
        Start-Sleep -Milliseconds 150
    }
    $since=[datetime]::UtcNow
    Write-TrialEvent 'WTS disconnected'
    $unavailable=0
    do {
        # An RDP disconnect can leave existing mappings available. Verify T separately.
        try {
            $reachable=([IO.File]::ReadAllText("$PSScriptRoot\manifest.json") | ConvertFrom-Json).trials.disk.key -ceq $manifest.trials.disk.key
        } catch [IO.IOException], [UnauthorizedAccessException] {
            $reachable=$false
        }
        $state=[TrialSession]::State(8)
        if (!$reachable -and $state -eq 4) { $unavailable=1 }
        if ($state -eq 0 -and $reachable) {break}
        if ($form.HasExited -or (Get-Date) -gt $end) {throw 'No live reconnect'}
        Start-Sleep -Milliseconds 500
    } while ($true)
    $elapsed=[int]([datetime]::UtcNow - $since).TotalSeconds
    if ($elapsed -lt 5 -or $form.HasExited) { throw 'Wait at least ten seconds before reconnecting' }
    Test-TrialSession
    Write-TrialEvent "T unavailable during disconnect=$unavailable"
    Write-TrialEvent "WTS reconnected pid=$($form.Id) seconds=$elapsed"
}
function Write-TrialEvent([string]$Name) {
    $stamp=[datetime]::UtcNow.ToString('o')
    $line="$stamp $channel $key $Step $Name"
    [IO.File]::AppendAllText("$work\trial.log",$line + [Environment]::NewLine)
    if ($AllowToolkitDrive -and [TrialSession]::State(8) -eq 0) {
        [IO.File]::AppendAllText("$PSScriptRoot\$Case.log",$line + [Environment]::NewLine)
    }
    Write-Output $line
}

function Test-TrialUser([bool]$CountRows) {
    $nonce=([guid]$key).ToString('D')
    [IO.File]::WriteAllText("$work\user.txt",'')
    if ($CountRows) {
        [IO.File]::WriteAllText("$work\rows67.txt",'')
        [IO.File]::WriteAllText("$work\verify67.flag",'')
    }
    $params=@('ENTERPRISE','/F',('"' + $work + '"'),'/N','MVPTester','/Execute',('"' + $work + '\StandUserCheck.epf"'),
              '/C',$nonce,'/DisableStartupDialogs','/DisableStartupMessages','/Out',('"' + $work + '\check.log"'))
    $reader=Start-Process -FilePath $exe -WindowStyle Hidden -PassThru -ArgumentList $params
    try {
        $end=(Get-Date).AddSeconds(90)
        while ($true) {
            try {
                if ([IO.File]::ReadAllText("$work\user.txt").Trim() -eq $nonce) { break }
            } catch [IO.IOException] {}
            if ($reader.HasExited -or (Get-Date) -gt $end) {throw 'No current user confirmation'}
            Start-Sleep -Milliseconds 500
        }
        if ($CountRows) {
            $entries=@(Get-ChildItem -LiteralPath $work -Filter 'entry084-*.flag' -File).Count
            $rows=[IO.File]::ReadAllText("$work\rows67.txt").Trim()
            $wantedEntries=if ($Case -eq 'dialog') { 0 } else { 1 }
            $wantedRows=if ($Case -in 'dialog','early') { '0' } else { '1' }
            if ($entries -ne $wantedEntries -or $rows -ne $wantedRows) { throw "Mismatch: entries=$entries rows=$rows" }
            Write-TrialEvent "entries=$entries rows=$rows"
            Write-Output "$key/$Step/$entries/$rows"
        }
    } finally {
        if (!$reader.HasExited) {
            Stop-Process -InputObject $reader -Force
            if (!$reader.WaitForExit(10000)) {throw 'Stand preflight did not exit'}
        }
    }
    Write-TrialEvent "MVPTester warning=off $((Get-Item -LiteralPath $exe).VersionInfo.FileVersion)"
}
if ($Step -eq 'Start') {
    if ($Case -in 'saved','missing','early' -and !$AllowTestClientStop) { throw 'Explicit permission to cut the single test process is required' }
    $null=New-Item -ItemType Directory -Path $work
    foreach ($file in '1Cv8.1CD','StandUserCheck.epf','Toolkit.epf') {
        Copy-Item -LiteralPath "$PSScriptRoot\$file" -Destination "$work\$file"
        if ((Get-FileHash -LiteralPath "$work\$file").Hash -ne $manifest.files.$file) {throw 'Wrong test file'}
    }
    [IO.File]::WriteAllText("$work\trial.id",$key)
} elseif ((Get-Item -LiteralPath $work).LinkType -or [IO.File]::ReadAllText("$work\trial.id") -cne $key) {
    throw 'Original test directory required'
}
foreach ($file in 'StandUserCheck.epf','Toolkit.epf') {
    if ((Get-FileHash -LiteralPath "$work\$file").Hash -ne $manifest.files.$file) {throw 'EPF changed'}
}
if ($Step -eq 'Confirm') {
    Confirm-BenchFinish
    return
}
if ($Step -eq 'Inspect' -or $Step -eq 'Finish') {
    if ($Case -in 'saved','missing','early' -and !(Test-Path -LiteralPath "$work\cut.ok")) {throw 'Cut not confirmed'}
    if ($Step -eq 'Inspect' -and $Case -eq 'disk') {
        # The worker may time out before the operator returns. Do not start another writer.
        $events=@(Get-Content -LiteralPath "$work\trial.log" -Encoding UTF8 |
            Where-Object { $_.Contains(" $channel $key Start ") })
        $starts=@($events | Where-Object { $_ -match ' started pid=\d+$' })
        $cuts=@($events | Where-Object { $_.EndsWith(' WTS disconnected') })
        $commits=@($events | Where-Object { $_.Contains(' commit observed.') })
        if ($starts.Count -ne 1 -or $cuts.Count -ne 1 -or $commits.Count -ne 1 -or
            $events.IndexOf($cuts[0]) -le $events.IndexOf($commits[0]) -or
            $events.IndexOf($commits[0]) -le $events.IndexOf($starts[0]) -or
            ($events -match ' WTS reconnected ') -or !(Test-Path -LiteralPath "$work\cutoff084.flag")) {
            throw 'Expected one coordinated cut and an expired watcher'
        }
        $client=Get-Process -Id ([int]($starts[0].Split('=')[-1]))
        $started=[datetimeoffset]::Parse($starts[0].Split(' ')[0]).UtcDateTime
        $cut=[datetimeoffset]::Parse($cuts[0].Split(' ')[0]).UtcDateTime
        $age=[int]([datetime]::UtcNow - $cut).TotalSeconds
        if ($age -lt 600 -or $client.Path -ne $exe -or $client.SessionId -ne (Get-Process -Id $PID).SessionId -or
            [math]::Abs(($client.StartTime.ToUniversalTime() - $started).TotalSeconds) -gt 5) {
            throw 'Need the original live 1C client after the watcher timeout'
        }
        Write-TrialEvent "WTS active after cut pid=$($client.Id) age=$age"
    }
    Test-TrialUser $true
    if ($Step -eq 'Inspect') { [IO.File]::WriteAllText("$work\inspected.ok",$key) }
    return
}
if ($Step -eq 'Resume' -and ($Case -eq 'dialog' -or !(Test-Path -LiteralPath "$work\inspected.ok"))) {
    throw 'Keep the original dialog session or inspect the copy first'
}
Test-TrialUser $false
$connect="startup;mode=dvc;channel=" + $channel
if ($Case -eq 'disk') { $connect='startup;mode=proxy;url=file://\\tsclient\T\Terminal\exchange;channel=' + $channel }
if ($Case -eq 'idle') { $connect="startup;mode=proxy;url=file://$series;channel=$channel" }
$params=@('ENTERPRISE','/F',('"' + $work + '"'),'/N','MVPTester','/Execute',('"' + $work + '\Toolkit.epf"'),
          '/C',$connect,'/DisableStartupDialogs','/DisableStartupMessages',
          '/Out',('"' + $work + '\form.log"'))
$form=Start-Process -FilePath $exe -WorkingDirectory $work -PassThru -ArgumentList $params
Write-TrialEvent "started pid=$($form.Id)"
if ($Case -eq 'idle') {
    [IO.File]::WriteAllText("$series\form-ready",$key)
    if ($BenchOnly) {
        Wait-TrialMarker 'bench-only'
        Write-TrialEvent 'Отдельный замер без разрыва. Сохраняйте подключение до окончания.'
    } else {
        Wait-TrialMarker 'cut'
        if ($BatchId) {
            Write-TrialEvent 'Запрос проверен. Дождитесь общего сигнала batch-ready.'
        } else {
            Write-TrialEvent 'Запрос проверен. Отключите mstsc без выхода из системы. Войдите в тот же сеанс через 10 секунд.'
        }
        [IO.File]::WriteAllText("$series\cut-seen",$key)
        Wait-BatchCut
        Wait-TrialReconnect
        [IO.File]::WriteAllText("$series\resumed",$key)
    }
    Wait-TrialMarker 'measuring'
    Write-TrialEvent 'Получена квитанция. Идут три серии, не закрывайте форму. watcher=45'
    Wait-TrialMarker 'finished'
    Write-TrialEvent 'Завершено. Проверено 246 чтений с квитанциями. Возвращён обычный опрос. Форму можно закрыть.'
    [IO.File]::WriteAllText("$series\confirmed",$key)
    return
}
if ($Step -ne 'Start') {return}
if ($Case -eq 'dialog') { Wait-BatchCut; return }
$end=(Get-Date).AddMinutes(10)
if ($Case -eq 'early') {
    while (!(Get-ChildItem -LiteralPath $work -Filter 'entry084-*.flag' -File)) {
        if ($form.HasExited -or (Get-Date) -gt $end) {throw 'No entry marker'}
        Start-Sleep -Milliseconds 100
    }
    Start-Sleep -Milliseconds 900
    if ($form.HasExited -or $form.Path -ne $exe -or [TrialSession]::State(8) -ne 0 -or
        (Test-Path -LiteralPath "$work\reply084.flag") -or (Test-Path -LiteralPath "$work\commit084.flag")) {
        throw 'Missed early cut or wrong case'
    }
    Stop-Process -InputObject $form -Force
    if (!$form.WaitForExit(10000)) {throw 'Unexpected client state'}
    [IO.File]::WriteAllText("$work\cut.ok",$Case)
    Write-TrialEvent 'dedicated client stopped after entry, before response'
    return
}
while (!(Test-Path -LiteralPath "$work\commit084.flag")) {
    if ($form.HasExited -or (Get-Date) -gt $end) { throw 'No commit marker. Do not resubmit.' }
    Start-Sleep -Milliseconds 100
}
if ($BatchId) {
    Write-TrialEvent 'commit observed. Wait for batch-ready.'
    Wait-BatchCut
} else {
    Write-TrialEvent 'commit observed. Disconnect mstsc now without signing out.'
}
if ($Case -eq 'disk') {
    Wait-TrialReconnect
    Test-TrialUser $true
    return
}
while ([TrialSession]::State(8) -ne 4) {
    if ($form.HasExited -or (Test-Path -LiteralPath "$work\reply084.flag") -or (Get-Date) -gt $end) {
        throw 'Missed disconnect window. Do not resubmit.'
    }
    Start-Sleep -Milliseconds 80
}
if (Test-Path -LiteralPath "$work\reply084.flag") {throw 'Reply already prepared'}
if ($Case -eq 'saved') {
    $end=(Get-Date).AddSeconds(40)
    while (!(Test-Path -LiteralPath "$work\reply084.flag")) {
        if ($form.HasExited -or (Get-Date) -gt $end) { throw 'No reply marker' }
        Start-Sleep -Milliseconds 100
    }
    Start-Sleep -Seconds 7
}
if ($form.HasExited -or $form.Path -ne $exe -or [TrialSession]::State(8) -ne 4 -or
    ($Case -eq 'missing' -and (Test-Path -LiteralPath "$work\reply084.flag"))) {throw 'Unsafe cut, inspect manually'}
Stop-Process -InputObject $form -Force
if (!$form.WaitForExit(10000)) {throw 'Unexpected client state'}
[IO.File]::WriteAllText("$work\cut.ok",$Case)
Write-TrialEvent 'dedicated client stopped after disconnect'
