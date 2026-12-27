param([Parameter(Mandatory)][string]$Stand)
$ErrorActionPreference = 'Stop'

# Do not open the source fixture or an old work directory with COM.
$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '../.local/parity093')).Path
$work = Get-Item -LiteralPath $Stand
if ($work.LinkType -or $work.Parent.FullName -ne $root -or $work.Name -notmatch '^http-[a-z0-9_]+$') {
    throw 'Unexpected stand path'
}
$db = Join-Path $work.FullName 'db'
$file = Join-Path $db '1Cv8.1CD'
if ((Get-Item -LiteralPath $db).LinkType -or (Get-Item -LiteralPath $file).LinkType -or
    (Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash -ne 'cfa7b49443fd2ba776d3a52b101a3485dfbd407f04ff95082773a9cb44006703') {
    throw 'Expected a fresh disposable DebugMcpPilot copy'
}

Add-Type @'
using System;
using System.Runtime.InteropServices;
[ComImport,Guid("BA4E52BD-DCB2-4BF7-BB29-84C1CA456A8F"),InterfaceType(ComInterfaceType.InterfaceIsDual)]
public interface ITestConnector {
 [DispId(11)]
 [return: MarshalAs(UnmanagedType.IDispatch)]
 object Connect([MarshalAs(UnmanagedType.BStr)] string str);
}
public class TestStand {
 public static object Open(string path, string user){return ((ITestConnector)Activator.CreateInstance(Type.GetTypeFromProgID("V83.COMConnector"))).Connect("File=\""+path+"\";Usr=\""+user+"\";");}
}
'@

function Read-TestProperty($obj, $name, $flag = 'GetProperty') {
    $obj.GetType().InvokeMember($name, $flag, $null, $obj, $null)
}

$con = [TestStand]::Open($db, 'ToolkitTester')
$users = Read-TestProperty $con 'ПользователиИнформационнойБазы'
$u = Read-TestProperty $users 'ТекущийПользователь' 'InvokeMethod'
$warn = Read-TestProperty (Read-TestProperty $u 'ЗащитаОтОпасныхДействий') 'ПредупреждатьОбОпасныхДействиях'
$user = Read-TestProperty $u 'Имя'
$conf = Read-TestProperty (Read-TestProperty $con 'Метаданные') 'Имя'
if ($conf -ne 'DebugMcpPilot' -or $user -ne 'ToolkitTester' -or $warn -ne $false) {
    throw 'Unexpected database, user or warning flag'
}

# DebugMcpPilot has no catalogs for the first-write lock in the EPF.
# Prepare only the missing shared identifier on this verified copy.
$store = Read-TestProperty $con 'ХранилищеОбщихНастроек'
$load = @('MCPToolkit.Identity', 'Database', [Type]::Missing, '')
$guid = $store.GetType().InvokeMember('Загрузить','InvokeMethod',$null,$store,$load)
if ($null -eq $guid -or $guid -is [DBNull]) {
    $guid = [Guid]::NewGuid().ToString()
    $save = @('MCPToolkit.Identity', 'Database', $guid, [Type]::Missing, '')
    $null = $store.GetType().InvokeMember('Сохранить','InvokeMethod',$null,$store,$save)
}
if ($guid -isnot [string] -or ([Guid]$guid) -eq [Guid]::Empty -or
    $store.GetType().InvokeMember('Загрузить','InvokeMethod',$null,$store,$load) -ne $guid) {
    throw 'Shared identity mismatch'
}
Write-Output ('fixture=' + ([Guid]$guid).ToString())
