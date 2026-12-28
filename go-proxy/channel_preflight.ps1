param([Parameter(Mandatory)][string]$Stand, [switch]$SecondUser, [switch]$EmbeddedLoopback)
$ErrorActionPreference='Stop'
if ($EmbeddedLoopback -and $SecondUser) { throw 'Choose one stand type' }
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
foreach ($key in @('qa1','qa2')){
 $db = Join-Path $Stand $key
 if (($SecondUser -and $key -eq 'qa1') -or $EmbeddedLoopback) {
  $root = (Resolve-Path (Join-Path $PSScriptRoot '../.local')).Path
  $dir = Get-Item -LiteralPath $Stand
  $pattern=if ($EmbeddedLoopback) { '^catalog-session-[a-z0-9_]+$' } else { '^channel-stand-[a-z0-9_]+$' }
  if ($dir.Parent.FullName -ne $root -or $dir.Name -notmatch $pattern -or
      $dir.LinkType -or (Get-Item $db).LinkType -or (Get-Item "$db/1Cv8.1CD").LinkType -or
      (Get-FileHash -LiteralPath "$db/1Cv8.1CD").Hash -ne '45b004dfb50c7f4c9ffcaa6d8ffab48d6230ca5fe26decf8564fc64625adb01a') {
   throw 'Expected a fresh disposable copy'
  }
 }
 $con=[TestStand]::Open($db,'MVPTester')
 function Read-TestProperty($obj,$name,$flag='GetProperty'){ $obj.GetType().InvokeMember($name,$flag,$null,$obj,$null) }
 $users=Read-TestProperty $con 'ПользователиИнформационнойБазы'
 $u=Read-TestProperty $users 'ТекущийПользователь' 'InvokeMethod'
 $warn=Read-TestProperty (Read-TestProperty $u 'ЗащитаОтОпасныхДействий') 'ПредупреждатьОбОпасныхДействиях'
 $user=Read-TestProperty $u 'Имя'
 Write-Output @($key,$user,$warn)
 if ($user -ne 'MVPTester' -or $warn -ne $false){throw 'bad user'}
 if ($EmbeddedLoopback -and $key -eq 'qa1') {
  # Only this new fixture copy. Use the same user settings as the form.
  # The one-use test credential arrives on stdin, never in the command line.
  $bearer=[Console]::ReadLine()
  if ($bearer -cnotmatch '^[0-9a-f]{32}$') { throw 'Missing stand credential' }
  $store=Read-TestProperty $con 'ХранилищеОбщихНастроек'
  $values=@{
   'ВыборАдресаВстроенногоСервера'='{"version":1,"kind":"loopback","interfaceId":"","displayName":"localhost","lastAddress":"127.0.0.1"}'
   'ТокенВстроенногоСервера'=$bearer
   'EmbeddedStand'=$dir.Name
  }
  foreach ($setting in $values.Keys) {
   $save=@('MCPToolkit',$setting,$values[$setting])
   $null=$store.GetType().InvokeMember('Сохранить','InvokeMethod',$null,$store,$save)
   $actual=$store.GetType().InvokeMember('Загрузить','InvokeMethod',$null,$store,@('MCPToolkit',$setting))
   if ($actual -cne $values[$setting]) { throw 'Embedded preflight settings mismatch' }
  }
  Write-Output 'Embedded loopback and per-run authorization confirmed'
 }
 if ($SecondUser -and $key -eq 'qa1'){
  function Set-TestProperty($obj,$name,$value){ $obj.GetType().InvokeMember($name,'SetProperty',$null,$obj,@($value)) }
  $peer=Read-TestProperty $users 'СоздатьПользователя' 'InvokeMethod'
  Set-TestProperty $peer 'Имя' 'MVPSecond'
  Set-TestProperty $peer 'АутентификацияСтандартная' $true
  $guard=Read-TestProperty $peer 'ЗащитаОтОпасныхДействий'
  Set-TestProperty $guard 'ПредупреждатьОбОпасныхДействиях' $false
  Set-TestProperty $peer 'ЗащитаОтОпасныхДействий' $guard
  $roles=Read-TestProperty $u 'Роли'
  $target=$peer.GetType().InvokeMember('Роли','GetProperty',$null,$peer,$null)
  foreach($role in $roles) {
   $null=$target.GetType().InvokeMember('Добавить','InvokeMethod',$null,$target,@($role))
  }
  Read-TestProperty $peer 'Записать' 'InvokeMethod'
  $conn=[TestStand]::Open($db,'MVPSecond')
  $actual=Read-TestProperty (Read-TestProperty $conn 'ПользователиИнформационнойБазы') 'ТекущийПользователь' 'InvokeMethod'
  $warn=Read-TestProperty (Read-TestProperty $actual 'ЗащитаОтОпасныхДействий') 'ПредупреждатьОбОпасныхДействиях'
  if ((Read-TestProperty $actual 'Имя') -ne 'MVPSecond' -or $warn -ne $false){throw 'bad second user'}
  Write-Output 'qa1 MVPSecond warning off'
 }
}
