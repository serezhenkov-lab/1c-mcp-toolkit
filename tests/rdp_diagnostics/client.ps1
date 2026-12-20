# Windows PowerShell, one disposable copy per run. No system or account changes.
param([switch]$LocalTest)
$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot
$remote = $root.StartsWith('\\tsclient\', [StringComparison]::OrdinalIgnoreCase)
if ($LocalTest -eq $remote) { throw 'Use -LocalTest only for a local rehearsal. RDP needs \\tsclient\...' }
if (!(Test-Path -LiteralPath "$root\start.json")) { throw 'Start host.py first' }
$run = Get-Content -LiteralPath "$root\start.json" -Raw | ConvertFrom-Json
if ($run.local -ne [bool]$LocalTest -or $run.id -notmatch '^[0-9a-f]{32}$') { throw 'Run mode mismatch' }
$work = Join-Path $env:TEMP ('ToolkitRdp-' + $run.id)
New-Item -ItemType Directory -Path $work | Out-Null
$manifest = Get-Content -LiteralPath "$root\manifest.json" -Raw | ConvertFrom-Json
$files = @('1Cv8.1CD','Toolkit.epf','Legacy.epf')
if ($run.deadline) { $files += 'Probe.epf' }
if ($run.load -eq 'before') { $files += 'Baseline.epf' }
foreach ($file in $files) {
    Copy-Item -LiteralPath "$root\$file" -Destination "$work\$file"
    if ((Get-FileHash -LiteralPath "$work\$file").Hash -ne $manifest.files.$file) { throw "Checksum mismatch $file" }
}

# Bind explicitly to the isolated test user before starting any Toolkit process.
Add-Type @'
using System;
using System.Runtime.InteropServices;
[ComImport,Guid("BA4E52BD-DCB2-4BF7-BB29-84C1CA456A8F"),InterfaceType(ComInterfaceType.InterfaceIsDual)]
public interface IStandConnector {
 [DispId(11)]
 [return: MarshalAs(UnmanagedType.IDispatch)]
 object Connect([MarshalAs(UnmanagedType.BStr)] string str);
}
public class StandConnection {
 public static object Open(string path) {
  return ((IStandConnector)Activator.CreateInstance(Type.GetTypeFromProgID("V83.COMConnector"))).Connect("File=\""+path+"\";Usr=\"MVPTester\";");
 }
}
'@
function Read-StandProperty($Object, $Name, $Flag='GetProperty') {
    $Object.GetType().InvokeMember($Name,$Flag,$null,$Object,$null)
}
$con = [StandConnection]::Open($work)
$users = Read-StandProperty $con 'ПользователиИнформационнойБазы'
$user = Read-StandProperty $users 'ТекущийПользователь' 'InvokeMethod'
$protection = Read-StandProperty $user 'ЗащитаОтОпасныхДействий'
if ((Read-StandProperty $user 'Имя') -ne 'MVPTester' -or
    (Read-StandProperty $protection 'ПредупреждатьОбОпасныхДействиях') -ne $false) {throw 'Unexpected user or protection'}
$ver = ([System.Type]::GetTypeFromProgID('V83.COMConnector')).GUID
$lib = (Get-Item "Registry::HKEY_CLASSES_ROOT\CLSID\{$ver}\InprocServer32").GetValue('')
$exe = Join-Path (Split-Path $lib) '1cv8c.exe'
$version = (Get-Item -LiteralPath $exe).VersionInfo.FileVersion
Write-Output "MVPTester, warning off, $version"

function Write-StandSnapshot($Name,$Value) {
    $text = ConvertTo-Json -InputObject $Value -Depth 6 -Compress
    [IO.File]::WriteAllText("$root\$Name.tmp",$text)
    [IO.File]::Move("$root\$Name.tmp","$root\$Name.json")
}
function Start-StandForm($channel,$file) {
    $arguments = @('ENTERPRISE','/F',('"' + $work + '"'),'/N','MVPTester','/Execute',('"' + $work + '\' + $file + '"'),
        '/C',('"startup;mode=proxy;url=file://' + $root + '\exchange;channel=' + $channel + '"'),
        '/DisableStartupDialogs','/DisableStartupMessages','/Out',('"' + $work + '\' + $file + $channel + '.log"'))
    Start-Process -FilePath $exe -WindowStyle Hidden -PassThru -ArgumentList $arguments
}
function Test-StandTime($Name) {
    $a = "$root\$Name.source"
    $b = "$root\$Name.moved"
    $file = Get-Item -LiteralPath $a
    $before = $file.LastWriteTimeUtc.Ticks.ToString()
    [IO.File]::Move($a,$b)
    $after = (Get-Item -LiteralPath $b).LastWriteTimeUtc.Ticks.ToString()
    Write-StandSnapshot $Name @{before=$before;after=$after;clientUtc=[DateTime]::UtcNow.ToString('o')}
}
function Read-StandIO {
    foreach ($child in $children) {
        $process = Get-CimInstance -ClassName Win32_Process -Filter ('ProcessId=' + $child.Id)
        if (!$process) { throw 'Test process unavailable' }
        [pscustomobject]@{read=$process.ReadOperationCount;write=$process.WriteOperationCount;other=$process.OtherOperationCount}
    }
}
$children = @()
try {
    Test-StandTime 'first'
    if ($run.load) {
        $epf = if ($run.load -eq 'before') {'Baseline.epf'} else {'Toolkit.epf'}
        $children += Start-StandForm '100' $epf
        $children += Start-StandForm '100' $epf
    } elseif ($run.deadline) {
        $children += Start-StandForm '100' 'Probe.epf'
    } else {
        $children += Start-StandForm '100' 'Toolkit.epf'
        $children += Start-StandForm '100' 'Legacy.epf'
        $children += Start-StandForm '101' 'Toolkit.epf'
    }
    Write-StandSnapshot 'ready' @{id=$run.id;version=$version;userChecked=$true;remote=$remote}
    $limit = [DateTime]::UtcNow.AddMinutes(25)
    while ([DateTime]::UtcNow -lt $limit) {
        Start-Sleep -Seconds 2
        foreach ($child in $children) { if ($child.HasExited) {throw 'Test client exited'} }
        try {
            if ([IO.File]::Exists("$root\stop")) {break}
            if ($run.load -and [IO.File]::Exists("$root\measure") -and ![IO.File]::Exists("$root\io.json")) {
                $sample = @(Read-StandIO)
                $timer = [Diagnostics.Stopwatch]::StartNew()
                Start-Sleep -Seconds 20
                $after = @(Read-StandIO)
                Write-StandSnapshot 'io' @{before=$sample;after=$after;elapsed_ms=$timer.ElapsedMilliseconds}
            }
            if ([IO.File]::Exists("$root\second.source")) {Test-StandTime 'second'}
        } catch [IO.IOException] { continue }
    }
} finally {
    foreach ($child in $children) {
        if (!$child.HasExited) { Stop-Process -InputObject $child -Force }
    }
}
