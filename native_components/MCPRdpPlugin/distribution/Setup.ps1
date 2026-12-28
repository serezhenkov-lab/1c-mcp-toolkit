# Windows PowerShell 5.1 x64. Package constants are filled by package.py.
[CmdletBinding()]
param(
    [Parameter(Mandatory=$true,Position=0)]
    [ValidateSet('Verify','Install','Status','Check','Unregister','EnableStartup','DisableStartup','Remove')]
    [string]$Action,
    [switch]$Stand,
    [string]$TestProfile
)
$ErrorActionPreference='Stop'
Set-StrictMode -Version Latest
if (![Environment]::Is64BitProcess -or $env:PROCESSOR_ARCHITECTURE -ne 'AMD64') { throw 'Use x64 PowerShell' }
$side='@@SIDE@@'
$version='@@RELEASE@@'
$hashes=@@HASHES@@
$manifestHash='@@MANIFEST@@'
$agentHash='@@AGENT@@'
$dev='@@ENVIRONMENT@@' -eq 'dev'
$suffix=if ($dev) {'-Dev'} else {''}
$tag=if ($Stand) {"$suffix-Stand"} else {$suffix}
$local=[Environment]::GetFolderPath('LocalApplicationData')
$startup=[Environment]::GetFolderPath('Startup')
if ($TestProfile) {
    # Isolated tests never redirect HKCU or the shell's real Startup folder.
    if (!$Stand -or $TestProfile -notmatch '^[A-Za-z]:\\' -or
        !(Test-Path -LiteralPath $TestProfile -PathType Container)) { throw 'Expected an isolated stand directory' }
    $local=(Get-Item -LiteralPath $TestProfile).FullName
    $startup=Join-Path $local 'stand-shortcuts'
}
$root=Join-Path $local "1C-MCP-Toolkit\RDP$tag\$side"
$dir=Join-Path $root $version
$plugin=Join-Path $dir 'MCPRdpPlugin.dll'
$agent=Join-Path $dir 'toolkit-agent.exe'
$shortcut=if ($startup) { Join-Path $startup "1C MCP Toolkit Agent$tag.lnk" } else { '' }
$slot="HKCU:\Software\Microsoft\Terminal Server Client\Default\AddIns\1CMCPToolkitDVC$tag"
if ($TestProfile) { $slot=Join-Path $local "stand-registration$suffix.txt" }

function Confirm-ToolkitFile([string]$path,[string]$hash) {
    $file=Get-Item -LiteralPath $path -Force
    if ($file.PSIsContainer -or ($file.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
        (Get-FileHash -LiteralPath $path -Algorithm SHA256).Hash -ne $hash) { throw "Unexpected file: $path" }
}
function Get-ToolkitRegistration {
    if (!(Test-Path -LiteralPath $slot)) { return '' }
    if ($TestProfile) {
        if ((Get-Item -LiteralPath $slot -Force).Attributes -band [IO.FileAttributes]::ReparsePoint) { throw 'Unexpected link' }
        $value=[IO.File]::ReadAllText($slot)
    } else {
        $key=Get-Item -LiteralPath $slot
        if ($key.ValueCount -ne 1 -or $key.SubKeyCount -ne 0 -or $key.GetValueNames()[0] -ne 'Name' -or
            $key.GetValueKind('Name') -ne 'String') { throw 'Foreign registration structure' }
        $value=$key.GetValue('Name')
    }
    if ($value -notmatch ('^'+[regex]::Escape($root)+'\\[0-9]{2}\.[A-Z][0-9]{2}\.[A-Z][0-9]{2}-[a-f0-9]{16}\\MCPRdpPlugin\.dll$')) {
        throw 'Foreign registration path'
    }
    return $value
}

function Get-ToolkitStartup {
    if (!$shortcut -or !(Test-Path -LiteralPath $shortcut)) { return '' }
    $file=Get-Item -LiteralPath $shortcut -Force
    if ($file.PSIsContainer -or ($file.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw 'Unexpected shortcut' }
    $link=(New-Object -ComObject WScript.Shell).CreateShortcut($shortcut)
    if ($link.Arguments -cne '--tray' -or $link.WindowStyle -ne 1 -or
        $link.TargetPath -notmatch ('^'+[regex]::Escape($root)+'\\[0-9]{2}\.[A-Z][0-9]{2}\.[A-Z][0-9]{2}-[a-f0-9]{16}\\toolkit-agent\.exe$')) {
        throw 'Foreign startup shortcut'
    }
    return $link.TargetPath
}

function Confirm-ToolkitJournal {
    $profileDir=Join-Path $local "1C-MCP-Toolkit-RDP-$side$suffix"
    if (!(Test-Path -LiteralPath $profileDir)) { return 'Absent' }
    $profileItem=Get-Item -LiteralPath $profileDir -Force
    if (!$profileItem.PSIsContainer -or ($profileItem.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw 'Unexpected agent profile'
    }
    if (!$agentHash) { throw 'Agent profile found. Use an agent kit to check pending work.' }
    $exe=if ($side -eq 'PC') { "$PSScriptRoot\..\Agent\toolkit-agent.exe" }
         elseif ($Action -eq 'Install') { "$PSScriptRoot\toolkit-agent.exe" }
         else { $agent }
    $handle=[IO.File]::Open($exe,'Open','Read','Read')
    try {
        Confirm-ToolkitFile $exe $agentHash
        $info=New-Object Diagnostics.ProcessStartInfo
        $info.FileName=$exe
        $info.Arguments=if ($side -eq 'PC') { '-pc -check' } else { '-check' }
        $info.UseShellExecute=$false
        $info.EnvironmentVariables['LOCALAPPDATA']=$local
        $info.RedirectStandardOutput=$true
        $info.RedirectStandardError=$true
        $process=[Diagnostics.Process]::Start($info)
        try {
            $diagnostic=$process.StandardError.ReadToEndAsync()
            $null=$process.StandardOutput.ReadToEnd()
            $process.WaitForExit()
            $null=$diagnostic.GetAwaiter().GetResult()
            if ($process.ExitCode -ne 0) { throw 'Agent check failed. Reconcile pending work before switching versions.' }
        } finally { $process.Dispose() }
    } finally { $handle.Dispose() }
    return 'Clear'
}

function Confirm-ToolkitKit {
    $kit=Split-Path $PSScriptRoot -Parent
    $manifest=Join-Path $kit 'manifest.json'
    # A terminal can receive just its side after full kit verification on PC.
    if ($Action -eq 'Install' -and !(Test-Path -LiteralPath $manifest)) { return }
    Confirm-ToolkitFile $manifest $manifestHash
    $data=Get-Content -Raw -Encoding UTF8 -LiteralPath $manifest | ConvertFrom-Json
    foreach ($file in $data.sha256.PSObject.Properties) {
        Confirm-ToolkitFile (Join-Path $kit $file.Name) $file.Value
    }
}
if ($Action -eq 'Verify') {
    Confirm-ToolkitKit
    return [pscustomobject]@{Version=$version;Verified=$true;AgentIncluded=[bool]$agentHash}
}
if ($Action -in 'EnableStartup','DisableStartup' -and $side -ne 'Agent') { throw 'Use Agent\Setup.ps1' }
if ($Action -in 'EnableStartup','DisableStartup' -and $Stand -and !$TestProfile) { throw 'A stand cannot change user startup' }

$lock=New-Object Threading.Mutex($false,"Local\1CMCPToolkitSetup$tag-$side")
if (!$lock.WaitOne(0)) { throw 'Another setup is running' }
try {
    for ($parent=$dir; $parent; $parent=Split-Path $parent -Parent) {
        if ((Test-Path -LiteralPath $parent) -and ((Get-Item -LiteralPath $parent -Force).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
            throw 'Unexpected link in installation path'
        }
        if ($parent -eq $local) { break }
    }
    $active=if ($side -eq 'PC') {Get-ToolkitRegistration} else {''}
    $auto=if ($side -eq 'Agent') {Get-ToolkitStartup} else {''}
    $journal='NotChecked'
    if ($Action -eq 'Unregister' -and $side -ne 'PC') { throw 'The terminal has no mstsc registration' }
    if ($Action -in 'Install','EnableStartup' -and $auto -and $auto -ne $agent) {
        throw 'Disable startup from the active agent kit before switching versions'
    }
    if ($Action -eq 'Remove' -and $auto -eq $agent) { throw 'Disable startup before removing this agent' }
    if ($Action -in 'Check','EnableStartup' -and !(Test-Path -LiteralPath $dir)) { throw 'Not installed' }
    if ($Action -eq 'Install') {
        Confirm-ToolkitKit
        foreach ($name in $hashes.Keys) { Confirm-ToolkitFile "$PSScriptRoot\$name" $hashes[$name] }
    }
    if ($side -in 'PC','Agent' -and ($Action -in 'Check','Install','EnableStartup' -or
        ($Action -eq 'Remove' -and (Test-Path -LiteralPath $dir)))) {
        $journal=Confirm-ToolkitJournal
    }
    if ($Action -eq 'Install' -and !(Test-Path -LiteralPath $dir)) {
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
    $installed=Test-Path -LiteralPath $dir
    if ($installed -and $Action -notin 'Unregister','DisableStartup') {
        foreach ($name in $hashes.Keys) { Confirm-ToolkitFile "$dir\$name" $hashes[$name] }
    }
    if ($side -eq 'PC') {
        if ((Get-ToolkitRegistration) -ne $active) { throw 'Registration changed' }
        if ($Action -eq 'Install' -and $active -ne $plugin) {
            if ($TestProfile) {
                [IO.File]::WriteAllText($slot,$plugin)
            } elseif (!$active) {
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
    if ($side -eq 'Agent' -and $Action -in 'EnableStartup','DisableStartup') {
        if (!$shortcut -or !(Test-Path -LiteralPath $startup -PathType Container) -or
            ((Get-Item -LiteralPath $startup -Force).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
            throw 'Startup folder unavailable'
        }
        if ((Get-ToolkitStartup) -ne $auto) { throw 'Startup changed' }
        if ($Action -eq 'EnableStartup' -and !$auto) {
            $link=(New-Object -ComObject WScript.Shell).CreateShortcut($shortcut)
            $link.TargetPath=$agent
            $link.WorkingDirectory=$dir
            $link.Arguments='--tray'
            $link.WindowStyle=1
            $link.Save()
        }
        if ($Action -eq 'DisableStartup' -and $auto -eq $agent) { [IO.File]::Delete($shortcut) }
        $auto=Get-ToolkitStartup
        if (($Action -eq 'EnableStartup') -ne ($auto -eq $agent)) { throw 'Startup verification failed' }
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
    [pscustomobject]@{Side=$side;Version=$version;Directory=$dir;Installed=$installed;Registered=($active -eq $plugin);
        ActiveDLL=$active;AgentIncluded=[bool]$agentHash;StartupEnabled=($auto -eq $agent);Journal=$journal}
} finally {
    $lock.ReleaseMutex()
    $lock.Dispose()
}
