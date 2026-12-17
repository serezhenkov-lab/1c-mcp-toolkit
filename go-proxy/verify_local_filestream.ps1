# Run from toolkit-core. Uses only two disposable copies of the local test fixture.
$ErrorActionPreference='Stop'
$root=Join-Path (Resolve-Path .local) ('task023-'+[guid]::NewGuid().ToString('N'))
$ch='qa023'
$sid=[guid]::NewGuid().ToString()
$channel=Join-Path $root $ch
$dir=Join-Path $channel $sid
$null=New-Item -ItemType Directory -Path $dir
$epf=Join-Path $root 'Toolkit.epf'
Copy-Item build/MCPToolkit__26_12_7_0834.epf $epf
$exe='C:\Program Files\1cv8\8.3.27.2342\bin\1cv8c.exe'
function Write-ProbeJson($path,$obj){
 [IO.File]::WriteAllText("$path.tmp",($obj|ConvertTo-Json -Compress -Depth 5))
 [IO.File]::Move("$path.tmp",$path)
}
function Publish-ProbeQuery($query){
 $key=[guid]::NewGuid().ToString()
 Write-ProbeJson "$dir\$key.request.json" @{id=$key;channel=$ch;expires_at=[datetime]::UtcNow.AddMinutes(3).ToString('yyyyMMddHHmmss');tool='execute_query';params=@{query=$query}}
 return "$dir\$key"
}
function Wait-ProbeFile($path){
 for($i=0;$i -lt 400;$i++){
 if(Test-Path -LiteralPath $path){return}
 Start-Sleep -Milliseconds 50
 }
 throw "timeout $path"
}
function Open-ProbeLock(){
 [IO.File]::Open("$channel\executor.lock",[IO.FileMode]::OpenOrCreate,[IO.FileAccess]::ReadWrite,[IO.FileShare]::Read)
}
Write-ProbeJson "$dir\session.json" @{version=1;channel=$ch}
Write-ProbeJson "$channel\current.json" @{version=1;channel=$ch;session=$sid}
$clients=@()
$root
try{
 foreach($i in 1,2){
 $base=New-Item -ItemType Directory -Path "$root\db$i"
 Copy-Item .local/core-check/db83/1Cv8.1CD "$base\1Cv8.1CD"
 $clients+=Start-Process -FilePath $exe -ArgumentList @('ENTERPRISE','/F',('"'+$base.FullName+'"'),'/N','MVPTester','/Execute',('"'+$epf+'"'),'/C',('"startup;mode=proxy;url=file://'+$root+';channel='+$ch+';auth=password;pwd="'),'/DisableStartupDialogs','/DisableStartupMessages','/Out',('"'+$root+'\client'+$i+'.log"')) -WindowStyle Hidden -PassThru
 Wait-ProbeFile "$channel\executor.lock"
 $key=Publish-ProbeQuery 'ВЫБРАТЬ 1 КАК Проверка'
 Wait-ProbeFile "$key.response.json"
 $result=Get-Content "$key.response.json" -Raw | ConvertFrom-Json
 if(!$result.success -or $result.data[0].Проверка -ne 1){throw "query failed $($result.error)"}
 "client count $i query OK"
 }
 Start-Sleep -Seconds 2
 $l=Open-ProbeLock
 try{
 $key=Publish-ProbeQuery 'ВЫБРАТЬ 2 КАК Проверка'
 Start-Sleep -Seconds 4
 [IO.File]::Move("$key.request.json","$key.withdrawn")
 'exclusive lock: withdrawal OK'
 }finally{$l.Dispose()}
 $next=Publish-ProbeQuery 'ВЫБРАТЬ 3 КАК Проверка'
 Wait-ProbeFile "$next.response.json"
 if((Test-Path "$key.running") -or (Test-Path "$key.response.json")){throw 'withdrawal failed'}
 'after release: next response OK'
 $q=(0..9 | ForEach-Object {"ВЫБРАТЬ $_ КАК Н"}) -join ' ОБЪЕДИНИТЬ ВСЕ '
 $sources=(1..7 | ForEach-Object {"($q) КАК Т$_"}) -join ', '
 $timer=[Diagnostics.Stopwatch]::StartNew()
 $long=Publish-ProbeQuery "ВЫБРАТЬ СУММА(Т1.Н + Т7.Н) КАК Итог ИЗ $sources"
 Wait-ProbeFile "$long.fence.json"
 $busy=0;$free=0
 while(!(Test-Path "$long.response.json") -and $timer.Elapsed.TotalSeconds -lt 60){
 try{$probe=Open-ProbeLock;$probe.Dispose();$free++}catch [IO.IOException]{if(($_.Exception.HResult -band 65535) -ne 32){throw};$busy++}
 Start-Sleep -Milliseconds 20
 }
 $out=Get-Content "$long.response.json" -Raw | ConvertFrom-Json
 "long query: ms=$($timer.ElapsedMilliseconds) busy=$busy free=$free result=$($out.data[0].Итог)"
 if(!$out.success -or $out.data[0].Итог -ne 90000000 -or $busy -lt 1){throw 'unexpected result'}
 if((Get-Content "$next.response.json" -Raw | ConvertFrom-Json).data[0].Проверка -ne 3){throw 'next failed'}
}finally{
 foreach($c in $clients){if(!$c.HasExited){$null=$c.CloseMainWindow();if(!$c.WaitForExit(3000)){$c.Kill();$c.WaitForExit()}}}
}
