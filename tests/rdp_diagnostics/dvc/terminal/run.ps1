param([switch]$LocalTest,[switch]$Pair,[switch]$Resources,[switch]$Recovery,[switch]$Transactions)
$ErrorActionPreference='Stop'
if ($Transactions -and ($Pair -or $Recovery -or $LocalTest -or $Resources)) { throw 'Use -Transactions alone' }
if ($Recovery -and ($Pair -or $LocalTest -or $Resources)) { throw 'Recovery requires one terminal form' }
if ($Resources -and ($Pair -or $LocalTest)) { throw 'Resources requires one terminal form' }
$root=$PSScriptRoot
if ($root.StartsWith('\\')) { throw 'Use the staged local copy' }
$manifest=Get-Content "$root\manifest.json" -Raw | ConvertFrom-Json
$channel=$manifest.channel
if ($channel -notmatch '^test066-[a-f0-9]{8}$') { throw 'Bad channel' }
if (!$LocalTest) {
    if ($env:SESSIONNAME -notlike 'RDP-*' -and !(Get-Process rdpclip -ErrorAction SilentlyContinue |
        Where-Object SessionId -eq (Get-Process -Id $PID).SessionId)) { throw 'Expected RDP' }
    $shares=@(Get-ChildItem -LiteralPath '\\tsclient\' -ErrorAction SilentlyContinue)
    $drives=@(65..90 | Where-Object { [IO.Directory]::Exists(('\\tsclient\' + [char]$_ + '\')) })
    if ($shares.Count -or $drives.Count) { throw 'Redirected resources are present. Reconnect without drives.' }
    Write-Output 'RDP: no visible tsclient shares or drives A-Z'
}
function Start-StandCopy([string]$channel,[string]$role) {
$run=@{id=[guid]::NewGuid().ToString('N')}
if ($role) { $run.id=$role+$run.id.Substring(1) }
Write-Output "Test $channel, Toolkit $($manifest.version), work: $env:TEMP\ToolkitRdp-$($run.id)"
# PREFLIGHT
if ($Transactions) { $verifyArguments=$arguments }
$arguments = @('ENTERPRISE','/F',('"' + $work + '"'),'/N','MVPTester','/Execute',('"' + $work + '\Toolkit.epf"'),
    '/C',('"startup;mode=dvc;channel=' + $channel + '"'),
    '/DisableStartupDialogs','/DisableStartupMessages','/Out',('"' + $work + '\form.log"'))
if ($LocalTest) {
    $form = Start-Process -FilePath $exe -WindowStyle Hidden -PassThru -ArgumentList $arguments
    try {
        Start-Sleep -Seconds 12
        $form.Refresh()
        Write-Output ("Local form: "+$form.MainWindowTitle)
        if (Test-Path "$work\form.log") { Get-Content "$work\form.log" -Encoding UTF8 -Tail 10 }
        if ($form.HasExited) { throw 'Early exit' }
    } finally {
        if (!$form.HasExited) { Stop-Process -InputObject $form -Force }
    }
} else {
    $form = Start-Process -FilePath $exe -PassThru -ArgumentList $arguments
    Write-Output "Started test 1C PID $($form.Id). Keep the form open."
    if ($Transactions) {
        $end=(Get-Date).AddMinutes(25)
        while (!(Test-Path -LiteralPath "$work\cut67.flag")) {
            if ($form.HasExited -or (Get-Date) -gt $end) { throw 'No transaction marker' }
            Start-Sleep -Milliseconds 50
        }
        if ($form.HasExited -or $form.Path -ne $exe) { throw 'Unexpected process' }
        Stop-Process -InputObject $form -Force
        if (!$form.WaitForExit(10000)) { throw 'Test client did not exit' }
        Start-Sleep 2
        $null=New-Item -Path "$work\verify67.flag" -ItemType File
        [IO.File]::WriteAllText("$work\user.txt",'')
        $reader=Start-Process -FilePath $exe -WindowStyle Hidden -PassThru -ArgumentList $verifyArguments
        try {
            $end=(Get-Date).AddSeconds(90)
            while ([IO.File]::ReadAllText("$work\user.txt").Trim() -ne $nonce) {
                if ($reader.HasExited -or (Get-Date) -gt $end) { throw 'Database verification failed' }
                Start-Sleep -Milliseconds 500
            }
            $rows=[IO.File]::ReadAllText("$work\rows67.txt").Trim()
            $count=@(Get-ChildItem -LiteralPath $work -Filter 'entry67-*.flag').Count
            Write-Output "$channel executions=$count rows=$rows"
            $expected=if ($role -eq 'a') {'0'} else {'1'}
            if ($count -ne 1 -or $rows -ne $expected) { throw 'Unexpected transaction outcome' }
        } finally {
            if (!$reader.HasExited) { Stop-Process -InputObject $reader -Force }
        }
    }
    if ($Recovery) {
        $end=(Get-Date).AddMinutes(45)
        foreach ($mode in 'saved','crash') {
            Write-Output "Waiting for $mode marker"
            while (!(Get-ChildItem -LiteralPath $work -Filter "r67-$mode-*.flag")) {
                if ($form.HasExited -or (Get-Date) -gt $end) { throw 'Recovery test stopped' }
                Start-Sleep -Milliseconds 100
            }
            if ($mode -eq 'saved') {
                # The host stays offline while the component persists the reply.
                Start-Sleep -Seconds 7
            }
            if ($form.HasExited -or $form.Path -ne $exe) { throw 'Unexpected test process' }
            Stop-Process -InputObject $form -Force
            if (!$form.WaitForExit(10000)) { throw 'Stand client did not exit' }
            Start-Sleep -Seconds 2
            $form=Start-Process -FilePath $exe -PassThru -ArgumentList $arguments
            Write-Output "Restarted same test database after $mode, PID $($form.Id)"
        }
        Start-Sleep -Seconds 20
        if ($form.HasExited) { throw 'Restart failed' }
        foreach ($mode in 'timeout','proxy','saved','crash') {
            $count=@(Get-ChildItem -LiteralPath $work -Filter "r67-$mode-*.flag").Count
            Write-Output "$mode executions = $count"
        }
        Write-Output 'Keep the restarted form open until the host check finishes.'
    }
    if ($Resources) {
        $end = (Get-Date).AddMinutes(45)
        $csv = Join-Path $work 'resources.csv'
        'UTC,handles,threads,private_bytes,cpu_ms' | Set-Content -LiteralPath $csv -Encoding ASCII
        $sample = 0
        while (!$form.HasExited -and (Get-Date) -lt $end) {
            $form.Refresh()
            if ($form.HasExited) { break }
            $line = '{0:HH:mm:ss},{1},{2},{3},{4:F0}' -f [datetime]::UtcNow,$form.HandleCount,$form.Threads.Count,$form.PrivateMemorySize64,$form.TotalProcessorTime.TotalMilliseconds
            Add-Content -LiteralPath $csv -Encoding ASCII -Value $line
            if ($sample++ % 5 -eq 0) { Write-Output $line }
            Start-Sleep -Seconds 2
        }
    }
}
}
if ($Pair -or $Transactions) {
    foreach ($role in 'a','b') { Start-StandCopy "$channel-$role" $role }
} else {
    Start-StandCopy $channel ''
}
