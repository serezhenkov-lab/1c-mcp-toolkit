$ErrorActionPreference='Stop'
$source=[IO.File]::ReadAllText("$PSScriptRoot\..\Connect-Agent.ps1")
$null=[scriptblock]::Create($source)
. ([scriptblock]::Create(($source -split '# Entry point')[0]))
function Assert-Rejected([scriptblock]$Operation,[string]$Message){
    try{& $Operation}catch{if($_.Exception.Message -like "*$Message*"){return};throw}
    throw 'Expected rejection'
}
$work=Join-Path ([IO.Path]::GetTempPath()) ('connect-'+[guid]::NewGuid().ToString('N'))
$null=New-Item -Path $work -ItemType Directory
try {
    $cert=[Convert]::ToBase64String([Text.Encoding]::ASCII.GetBytes('test-certificate'))
    $fp=Get-PublicID $cert
    $file="$work\peer.json"
    Write-Settings $file (@{certificate=$cert}|ConvertTo-Json)
    Confirm-Pair $file $cert $fp @()
    Assert-Rejected {Confirm-Pair $file $cert ('0'*64) @()} 'Отпечатки'
    Assert-Rejected {Confirm-Pair $file 'YQ==' (Get-PublicID 'YQ==') @()} 'другой сертификат'
    $initial=Get-Digest $file
    Write-Settings $file '{}'
    $saved=@(Get-ChildItem -LiteralPath $work -Filter '*.previous')
    if($saved.Count -ne 1 -or (Get-Digest $saved[0].FullName) -ne $initial){throw 'Backup mismatch'}
    $roots=New-Exchange "$work\exchange"
    $again=New-Exchange "$work\exchange"
    if($roots.send -eq $roots.receive -or $roots.send -ne $again.send -or !(Test-Path $again.receive)){throw 'Exchange mismatch'}
    if(((Get-StandardAccess) -join ',') -cne 'list,upload,download,list_1c,start_1c,ensure_toolkit,list_tasks,run_task,list_processes,stop_process'){throw 'Unexpected permissions'}
    Assert-Rejected {Select-One @() '1C'} 'Не найдено'
    if((Select-One @([pscustomobject]@{name='test'}) '1C').name -ne 'test'){throw 'Target mismatch'}
    'PASS'
}finally{
    if((Split-Path $work -Parent) -eq [IO.Path]::GetTempPath().TrimEnd('\') -and (Split-Path $work -Leaf) -match '^connect-[0-9a-f]{32}$'){
        Remove-Item -LiteralPath $work -Recurse -Force
    }
}
