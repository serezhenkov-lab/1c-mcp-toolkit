function Stop-TestChild($child) {
    if ($child -and !$child.HasExited) {
        Stop-Process -InputObject $child -Force
        if (!$child.WaitForExit(10000)) {throw 'Test child still running'}
    }
}
function Start-TestForm($file,$url,$channel) {
    $argList=@('ENTERPRISE','/F',('"' + $work + '"'),'/N','MVPTester','/Execute',('"' + $work + '\' + $file + '"'),
        '/C',('"startup;mode=proxy;url=' + $url + ';channel=' + $channel + '"'),
        '/DisableStartupDialogs','/DisableStartupMessages','/Out',('"' + $work + '\' + $file + $channel + '.log"'))
    Start-Process -FilePath $exe -WindowStyle Hidden -PassThru -ArgumentList $argList
}
function Wait-TestSignal($signal) {
    $limit=[DateTime]::UtcNow.AddMinutes(12)
    while (![IO.File]::Exists("$root\$signal")) {
        if ([IO.File]::Exists("$root\stop") -or [DateTime]::UtcNow -gt $limit) {throw "Stopped at $signal"}
        if ($form -and $form.HasExited) {throw 'Test form exited'}
        Start-Sleep -Milliseconds 500
    }
}
function Invoke-TestRpc($method,$params,$id) {
    $msg=@{jsonrpc='2.0';method=$method;params=$params}
    if ($id) {$msg.id=$id}
    $body=[Text.Encoding]::UTF8.GetBytes(($msg|ConvertTo-Json -Depth 10 -Compress))
    $reply=Invoke-WebRequest -UseBasicParsing -Uri "$base/mcp?channel=web68" -Method Post -Headers $headers -ContentType 'application/json' -Body $body -TimeoutSec 60
    if (!$id) {return}
    if ($id -eq 1) {$headers['Mcp-Session-Id']=[string]$reply.Headers['Mcp-Session-Id']}
    $obj=[Text.Encoding]::UTF8.GetString($reply.RawContentStream.ToArray()) | ConvertFrom-Json
    if ($obj.error -or $obj.result.isError) {throw "MCP error $method $id $($obj.error.message)"}
    return $obj.result
}
$form=$null
$proxy=$null
try {
    $listener=[Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback,0)
    $listener.Start()
    $port=$listener.LocalEndpoint.Port
    $listener.Stop()
    $base="http://127.0.0.1:$port"
    $cfg=@{port=$port;channels=@();auto_register=$false;rdp_dvc=$false;monitor=@{enabled=$false}}
    [IO.File]::WriteAllText("$work\config.json",($cfg|ConvertTo-Json -Compress))
    $proxy=Start-Process -FilePath "$work\proxy.exe" -WorkingDirectory $work -ArgumentList '-config config.json -http-channel web68 -journal-copy journal\operations.sqlite3' -PassThru -WindowStyle Hidden -RedirectStandardError "$work\proxy.log"
    Start-Sleep -Seconds 2
    if ($proxy.HasExited -or (Invoke-RestMethod "$base/health").status -ne 'healthy') {throw "HTTP proxy unavailable $work\proxy.log"}
    $form=Start-TestForm 'Toolkit.epf' $base 'web68'
    $limit=[DateTime]::UtcNow.AddSeconds(100)
    while ((Invoke-RestMethod "$base/health").active_channels_count -ne 1) {
        if ($form.HasExited -or $proxy.HasExited -or [DateTime]::UtcNow -gt $limit) {throw "No HTTP form $work"}
        Start-Sleep -Seconds 1
    }
    $headers=@{Accept='application/json, text/event-stream'}
    $init=Invoke-TestRpc 'initialize' @{protocolVersion='2025-03-26';capabilities=@{};clientInfo=@{name='stand68';version='1'}} 1
    $headers['MCP-Protocol-Version']=$init.protocolVersion
    Invoke-TestRpc 'notifications/initialized' @{} 0
    foreach ($n in 68,69) {
        $reply=Invoke-TestRpc 'tools/call' @{name='execute_query';arguments=@{query="ВЫБРАТЬ $n КАК Ответ"}} $n
        $result=$reply.structuredContent.result
        if ($result.data.Count -ne 1 -or $result.data[0].Ответ -ne $n) {throw "Bad HTTP result $n $($result.error)"}
    }
    Write-Output 'HTTP 2/2'
    Stop-TestChild $form
    $form=$null
    Stop-TestChild $proxy
    $proxy=$null
    Write-StandSnapshot 'http' @{version=$version;remote=$remote;userChecked=$true;count=2;id=$run.id}
    foreach ($build in 'Q21','Q06') {
        Wait-TestSignal "start-$build"
        $epf=if ($build -eq 'Q21') {'Toolkit.epf'} else {'Legacy.epf'}
        $form=Start-TestForm $epf ('file://'+$root+'\exchange') 'files68'
        Write-Output "File $build started"
        Wait-TestSignal "close-$build"
        Stop-TestChild $form
        $form=$null
        Write-StandSnapshot "closed-$build" @{id=$run.id}
    }
    Write-Output 'Finished'
} finally {
    Stop-TestChild $form
    Stop-TestChild $proxy
    Write-StandSnapshot 'end' @{id=$run.id}
}
