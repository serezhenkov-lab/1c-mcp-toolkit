# Windows PowerShell 5.1 x64. Package constants are filled by package.py.
[CmdletBinding()]
param(
    [Parameter(Mandatory=$true,Position=0)]
    [ValidateSet('Install','Status','Unregister','Remove')]
    [string]$Action,
    [switch]$Stand
)
$ErrorActionPreference='Stop'
Set-StrictMode -Version Latest
if (![Environment]::Is64BitProcess -or $env:PROCESSOR_ARCHITECTURE -ne 'AMD64') { throw 'Use x64 PowerShell' }
$side='@@SIDE@@'
$version='@@RELEASE@@'
$hashes=@@HASHES@@
$tag=if ($Stand) {'-Stand'} else {''}
$root=Join-Path ([Environment]::GetFolderPath('LocalApplicationData')) "1C-MCP-Toolkit\RDP$tag\$side"
$dir=Join-Path $root $version
$plugin=Join-Path $dir 'MCPRdpPlugin.dll'
$slot="HKCU:\Software\Microsoft\Terminal Server Client\Default\AddIns\1CMCPToolkitDVC$tag"

function Confirm-ToolkitFile([string]$path,[string]$hash) {
    $file=Get-Item -LiteralPath $path -Force
    if ($file.PSIsContainer -or ($file.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
        (Get-FileHash -LiteralPath $path -Algorithm SHA256).Hash -ne $hash) { throw "Unexpected file: $path" }
}
function Get-ToolkitRegistration {
    if (!(Test-Path -LiteralPath $slot)) { return '' }
    $key=Get-Item -LiteralPath $slot
    if ($key.ValueCount -ne 1 -or $key.SubKeyCount -ne 0 -or $key.GetValueNames()[0] -ne 'Name' -or
        $key.GetValueKind('Name') -ne 'String') { throw 'Foreign registration structure' }
    $value=$key.GetValue('Name')
    if ($value -notmatch ('^'+[regex]::Escape($root)+'\\[0-9]{2}\.[A-Z][0-9]{2}\.[A-Z][0-9]{2}-[a-f0-9]{16}\\MCPRdpPlugin\.dll$')) {
        throw 'Foreign registration path'
    }
    return $value
}

$lock=New-Object Threading.Mutex($false,"Local\1CMCPToolkitSetup$tag-$side")
if (!$lock.WaitOne(0)) { throw 'Another setup is running' }
try {
    for ($parent=$dir; $parent -and $parent -ne [Environment]::GetFolderPath('LocalApplicationData'); $parent=Split-Path $parent -Parent) {
        if ((Test-Path -LiteralPath $parent) -and ((Get-Item -LiteralPath $parent -Force).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
            throw 'Unexpected link in installation path'
        }
    }
    $active=if ($side -eq 'PC') {Get-ToolkitRegistration} else {''}
    if ($Action -eq 'Unregister' -and $side -ne 'PC') { throw 'The terminal has no mstsc registration' }
    if ($Action -eq 'Install') {
        foreach ($name in $hashes.Keys) { Confirm-ToolkitFile "$PSScriptRoot\$name" $hashes[$name] }
        if (!(Test-Path -LiteralPath $dir)) {
            $null=[IO.Directory]::CreateDirectory($root)
            $tmp=Join-Path $root ([guid]::NewGuid().ToString('N'))
            $null=New-Item -Path $tmp -ItemType Directory
            try {
                foreach ($name in $hashes.Keys) {
                    [IO.File]::Copy("$PSScriptRoot\$name","$tmp\$name")
                    Confirm-ToolkitFile "$tmp\$name" $hashes[$name]
                }
                [IO.Directory]::Move($tmp,$dir)
            } finally {
                if ([IO.Directory]::Exists($tmp)) {
                    foreach ($name in $hashes.Keys) { [IO.File]::Delete("$tmp\$name") }
                    [IO.Directory]::Delete($tmp)
                }
            }
        }
    }
    $installed=Test-Path -LiteralPath $dir
    if ($installed -and $Action -ne 'Unregister') {
        foreach ($name in $hashes.Keys) { Confirm-ToolkitFile "$dir\$name" $hashes[$name] }
    }
    if ($side -eq 'PC') {
        if ((Get-ToolkitRegistration) -ne $active) { throw 'Registration changed' }
        if ($Action -eq 'Install' -and $active -ne $plugin) {
            if (!$active) {
                $parent=Split-Path $slot -Parent
                if (!(Test-Path -LiteralPath $parent)) {
                    $namespace=[Microsoft.Win32.Registry]::CurrentUser.CreateSubKey($parent.Substring(6))
                    $namespace.Dispose()
                }
                $null=New-Item -Path $slot
                try { $null=New-ItemProperty -LiteralPath $slot -Name Name -PropertyType String -Value $plugin }
                catch {
                    $key=Get-Item -LiteralPath $slot
                    if (!$key.ValueCount -and !$key.SubKeyCount) { Remove-Item -LiteralPath $slot }
                    throw
                }
            } else {
                Set-ItemProperty -LiteralPath $slot -Name Name -Value $plugin
            }
        }
        if ($Action -in 'Remove','Unregister' -and $active -eq $plugin) {
            Remove-Item -LiteralPath $slot
        }
        $active=Get-ToolkitRegistration
        if ($Action -eq 'Install' -and $active -ne $plugin) { throw 'Registration verification failed' }
    }
    if ($Action -eq 'Remove' -and $installed) {
        # Check all files before removing any. Never delete an entire tree.
        $handles=@()
        try {
            foreach ($name in $hashes.Keys) {
                $handles += [IO.File]::Open("$dir\$name",'Open','Read','None')
            }
        } finally { foreach ($handle in $handles) { $handle.Dispose() } }
        foreach ($name in $hashes.Keys) { [IO.File]::Delete("$dir\$name") }
        if (!(Get-ChildItem -LiteralPath $dir -Force)) { [IO.Directory]::Delete($dir) }
        $installed=$false
    }
    [pscustomobject]@{Side=$side;Version=$version;Directory=$dir;Installed=$installed;Registered=($active -eq $plugin);ActiveDLL=$active}
} finally {
    $lock.ReleaseMutex()
    $lock.Dispose()
}
