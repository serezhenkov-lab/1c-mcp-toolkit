param([Parameter(Mandatory)][string]$Stand, [switch]$SecondUser)
$ErrorActionPreference='Stop'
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
 if ($SecondUser -and $key -eq 'qa1') {
  $root = (Resolve-Path (Join-Path $PSScriptRoot '../.local')).Path
  $dir = Get-Item -LiteralPath $Stand
  if ($dir.Parent.FullName -ne $root -or $dir.Name -notmatch '^channel-stand-[a-z0-9_]+$' -or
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
