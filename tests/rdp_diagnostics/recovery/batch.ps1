# One coordinated RDP interruption. Only children of this launcher are supervised.
param([Parameter(Mandatory)][ValidateSet('Start','InspectResume','Finish')][string]$Action)
$ErrorActionPreference='Stop'
Set-StrictMode -Version Latest
if ($PSScriptRoot -notmatch '^\\\\tsclient\\T\\Terminal$' -or $env:TEMP.StartsWith('\\')) {
    throw 'Only the isolated T drive and a local test directory are supported'
}
$series="$PSScriptRoot\exchange\series092"
$id=[IO.File]::ReadAllText("$series\pc-ready")
if ($id -cnotmatch '^[0-9a-f]{32}$') {throw 'Start a new PC test first'}
$batch=Join-Path $env:TEMP "ToolkitBatch-$id"
$terminal="$PSScriptRoot\worker084.ps1"
$cases='dialog','saved','missing','disk','idle'
function Write-BatchMark([string]$Event) {
    $text=[datetime]::UtcNow.ToString('o') + " $id $Action $Event"
    [IO.File]::AppendAllText("$PSScriptRoot\batch.log",$text+[Environment]::NewLine)
    Write-Output $text
}
function Invoke-TrialStep([string]$Case,[string]$Step) {
    $arguments=@('-NoProfile','-File',$terminal,'-Case',$Case,'-Step',$Step,'-AllowToolkitDrive')
    if ($Step -eq 'Start') {
        $arguments+=@('-BatchId',$id)
        if ($Case -in 'missing','saved') { $arguments+='-AllowTestClientStop' }
        return Start-Process -FilePath "$PSHOME\powershell.exe" -ArgumentList $arguments -PassThru -WindowStyle Hidden -WorkingDirectory $batch -RedirectStandardOutput "$batch\$Case.log" -RedirectStandardError "$batch\$Case.err"
    }
    # A separate PowerShell process per step keeps Add-Type and errors isolated.
    & "$PSHOME\powershell.exe" @arguments
    if ($LASTEXITCODE -ne 0) {throw "Failed $Case $Step"}
    Write-BatchMark "$Case $Step OK"
}
if ($Action -eq 'Start') {
    $null=New-Item -ItemType Directory -Path $batch
    [IO.File]::WriteAllText("$batch\batch.id",$id)
    $manifest=Get-Content -Raw -LiteralPath "$PSScriptRoot\manifest.json" | ConvertFrom-Json
    foreach ($case in $cases) {
        $key=if ($case -eq 'idle') {$id} else {$manifest.trials.$case.key}
        if ($key -cnotmatch '^[0-9a-f]{32}$' -or (Test-Path -LiteralPath "$env:TEMP\ToolkitRdp-$key")) {
            throw 'A new copy is required for every case. Never restart an incomplete batch.'
        }
    }
    $workers=@{}
    foreach ($case in $cases) { $workers[$case]=Invoke-TrialStep $case Start }
    Write-BatchMark 'Запущено пять проверок. Не отключайте сеанс до сигнала batch-ready.'
    $limit=(Get-Date).AddMinutes(10)
    $reported=@{}
    while ($reported.Count -lt $cases.Count) {
        foreach ($case in $cases) {
            if ($workers[$case].HasExited) {throw "Worker stopped: $case. Do not repeat. Inspect its local log."}
            if (!$reported[$case] -and [IO.File]::Exists("$batch\$case.ready") -and [IO.File]::ReadAllText("$batch\$case.ready") -ceq $id) {
                $reported[$case]=$true
                Write-BatchMark "$case ready"
            }
        }
        if ((Get-Date) -gt $limit) {throw 'Batch not ready. Do not disconnect or repeat.'}
        Start-Sleep -Milliseconds 100
    }
    if ([IO.File]::ReadAllText("$series\cut-seen") -cne $id) {throw 'Wrong idle trial'}
    foreach ($case in 'saved','missing','disk') {
        $work=Join-Path $env:TEMP ("ToolkitRdp-" + $manifest.trials.$case.key)
        if (![IO.File]::Exists("$work\commit084.flag") -or [IO.File]::Exists("$work\reply084.flag") -or
             [IO.File]::Exists("$work\cutoff084.flag")) {throw 'Missed interruption window'}
    }
    [IO.File]::WriteAllText("$batch\all.ready",$id)
    [IO.File]::WriteAllText("$series\batch-ready",$id)
    Write-BatchMark 'batch-ready. После сверки диалога и журналов отключите mstsc без выхода из системы. Вернитесь через 30 секунд.'
    return
}
if ([IO.File]::ReadAllText("$batch\all.ready") -cne $id) {throw 'No matching test session'}
if ($Action -eq 'InspectResume') {
    foreach ($case in 'saved','missing') { Invoke-TrialStep $case Inspect }
    foreach ($case in 'saved','missing') { Invoke-TrialStep $case Resume }
} else {
    $failed=@()
    foreach ($case in 'saved','missing','dialog','disk') {
        try { Invoke-TrialStep $case Finish }
        catch { $failed+=$case; Write-BatchMark "$case Finish failed" }
    }
    if ($failed.Count) { throw "Check counts independently: $failed" }
}
