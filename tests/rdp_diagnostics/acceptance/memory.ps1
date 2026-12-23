Write-Output "Monitoring 1C PID $($form.Id). Keep this form open until the host finishes."
$csv="$work\memory68.csv"
[IO.File]::WriteAllText($csv,"utc,pid,private,working,handles,threads,cpu"+[Environment]::NewLine)
$timer=[Diagnostics.Stopwatch]::StartNew()
while (!$form.HasExited -and $timer.Elapsed.TotalMinutes -lt 60) {
    $form.Refresh()
    if ($form.HasExited) {break}
    $row=[string]::Join(',', [string[]]@([DateTime]::UtcNow.ToString("o"),$form.Id,$form.PrivateMemorySize64,$form.WorkingSet64,$form.HandleCount,$form.Threads.Count,[long]$form.TotalProcessorTime.TotalMilliseconds))
    try {
        [IO.File]::AppendAllText($csv,$row+[Environment]::NewLine)
    } catch [IO.IOException] {
        Start-Sleep -Milliseconds 250
        [IO.File]::AppendAllText($csv,$row+[Environment]::NewLine)
    }
    if ($timer.Elapsed.Seconds % 30 -eq 0) {Write-Output $row}
    if ($form.WaitForExit(1000)) {break}
}
Write-Output "Monitoring finished. $csv"
}
Start-StandCopy $channel ''
