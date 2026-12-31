# Embedded by build_agent_setup.py. No settings or target paths supplied by the network.
[CmdletBinding()]
param(
    [Parameter(Mandatory=$true)][ValidateSet('Install','Repair','Remove')][string]$Action,
    [switch]$Startup,
    [switch]$Linked,
    [switch]$Pending,
    [switch]$Upgrade,
    [string]$SeenPeer,
    [string]$SeenPolicy,
    [string]$SeenTerminal,
    [switch]$Stand,
    [string]$TestProfile
)
$ErrorActionPreference='Stop'
Set-StrictMode -Version Latest
if ($PSVersionTable.PSVersion -lt [Version]'5.1' -or ![Environment]::Is64BitProcess) { exit 1 }
$release='@@RELEASE@@'
$suffix='@@SUFFIX@@'
$expected='@@AGENT@@'
$pair='@@PAIR@@' -eq 'yes'
$canUpgrade='@@UPGRADE@@' -eq 'yes'
$epfHash='@@EPF@@'
$tag=$suffix
$local=[Environment]::GetFolderPath('LocalApplicationData')
$shortcuts=[Environment]::GetFolderPath('Startup')
$options=@{}
if ($Stand -or $TestProfile) {
    if (!$Stand -or !$TestProfile -or $TestProfile -notmatch '^[A-Za-z]:\\' -or
            !(Test-Path -LiteralPath $TestProfile -PathType Container)) { exit 1 }
    $local=(Get-Item -LiteralPath $TestProfile).FullName
    $tag+='-Stand'
    $shortcuts=Join-Path $local 'stand-shortcuts'
    $options=@{Stand=$true; TestProfile=$local}
}
$root=Join-Path $local "1C-MCP-Toolkit\RDP$tag\Agent"
$dir=Join-Path $root $release
$agent=Join-Path $dir 'toolkit-agent.exe'
$profileDir=Join-Path $local "1C-MCP-Toolkit-RDP-Agent$suffix"
$peer=Join-Path $profileDir 'peer-pc.json'
$identity=Join-Path $profileDir 'identity.pem'
$invitation=Join-Path $profileDir 'pending-pair.json'
$policy=Join-Path $profileDir 'policy.json'
$link=Join-Path $shortcuts "1C MCP Toolkit Agent$tag.lnk"
$setup=Join-Path $PSScriptRoot 'Setup.ps1'
$source=Join-Path $PSScriptRoot 'toolkit-agent.exe'
if ($epfHash) {
    $epfSource=Join-Path $PSScriptRoot '@@EPF_NAME@@'
    $epf=Join-Path $dir '@@EPF_NAME@@'
}
$instance="Local\1C.MCP.Toolkit.RDPSessionAgent$tag"

function Assert-AgentPath([string]$Path) {
    if ($Path -notmatch '^[A-Za-z]:\\') {throw 'Local paths only'}
    for ($p=$Path; $p; $p=[IO.Path]::GetDirectoryName($p)) {
        if ((Test-Path -LiteralPath $p) -and
            ((Get-Item -LiteralPath $p -Force).Attributes -band [IO.FileAttributes]::ReparsePoint)) {throw 'Unexpected link'}
    }
}

function Get-StartupTarget {
    if (!(Test-Path -LiteralPath $link)) {return ''}
    Assert-AgentPath $link
    $entry=(New-Object -ComObject WScript.Shell).CreateShortcut($link)
    if ($entry.WindowStyle -ne 1 -or $entry.Arguments -cne '--tray' -or
        $entry.TargetPath -notmatch ('^'+[regex]::Escape($root)+'\\[0-9]{2}\.[A-Z][0-9]{2}\.[A-Z][0-9]{2}-[a-f0-9]{16}\\toolkit-agent\.exe$')) {
        throw 'Unexpected shortcut'
    }
    Assert-AgentPath $entry.TargetPath
    return $entry.TargetPath
}

function Invoke-LocalAgent([string]$Path,[string]$Argument,[switch]$Interactive) {
    $lock=[IO.File]::Open($Path,'Open','Read','Read')
    try {
        if ((Get-FileHash -LiteralPath $Path).Hash -ne $expected) {throw 'Wrong executable'}
        $info=New-Object Diagnostics.ProcessStartInfo
        $info.FileName=$Path
        $info.WorkingDirectory=Split-Path $Path -Parent
        $info.Arguments=$Argument
        $info.UseShellExecute=$false
        $info.CreateNoWindow=!$Interactive
        $info.EnvironmentVariables['LOCALAPPDATA']=$local
        $process=[Diagnostics.Process]::Start($info)
        try {
            if ($Interactive) {
                if ($process.WaitForExit(1250)) {throw 'Agent exited before startup'}
            } else {
                $process.WaitForExit()
                if ($process.ExitCode -ne 0) {throw 'Agent rejected the operation'}
            }
        } finally {$process.Dispose()}
    } finally {$lock.Dispose()}
}

function Test-TrustState([switch]$AfterUpgrade) {
    if ((Test-Path -LiteralPath $peer -PathType Leaf) -ne [bool]$Linked -or
        (Test-Path -LiteralPath $invitation -PathType Leaf) -ne [bool]$Pending -or
        ($Pending -and !$pair)) {return $false}
    if ($SeenPeer) {
        Assert-AgentPath $peer
        Assert-AgentPath $policy
        if ((Get-FileHash -LiteralPath $peer).Hash -ne $SeenPeer) {return $false}
        if (!$AfterUpgrade) {
            $state=if (Test-Path -LiteralPath $policy) {(Get-FileHash -LiteralPath $policy).Hash} else {'absent'}
            if ($state -ne $SeenPolicy) {return $false}
        }
    }
    return $true
}

function Invoke-AgentService {
    foreach ($p in $agent,$peer,$invitation,$policy,$link,$source,$setup) {Assert-AgentPath $p}
    if ((Get-FileHash -LiteralPath $source).Hash -ne $expected -or
        (Get-FileHash -LiteralPath $setup).Hash -ne '@@SETUP@@') {throw 'Wrong package'}
    if (($SeenPeer -or $SeenPolicy) -and (!$Linked -or $Pending -or !$canUpgrade -or
        $SeenPeer -cnotmatch '\A[a-f0-9]{64}\z' -or $SeenPolicy -cnotmatch '\A([a-f0-9]{64}|absent)\z')) {return 14}
    if ($Upgrade -and (!$canUpgrade -or !$pair -or $suffix -or !$Linked -or $Pending -or $Action -eq 'Remove' -or
        !$SeenPeer -or $SeenTerminal -cnotmatch '\A[a-f0-9]{64}\z')) {return 14}
    if ($Upgrade) {Assert-AgentPath $identity}
    if (!(Test-TrustState)) {return 14}
    # An unlinked legacy policy must never turn into a confirmed grant.
    if ($Action -ne 'Remove' -and $pair -and !$Linked -and !$Pending -and (Test-Path -LiteralPath $policy)) {
        return 13
    }
    $mutex=$null
    if ([Threading.Mutex]::TryOpenExisting($instance,[ref]$mutex)) {
        $mutex.Dispose()
        return 10
    }
    $old=Get-StartupTarget
    $oldBytes=if ($old) {[IO.File]::ReadAllBytes($link)}
    $exists=Test-Path -LiteralPath $agent -PathType Leaf
    if ((Test-Path -LiteralPath $dir -PathType Container) -eq ($Action -eq 'Install') -or
        ($Action -eq 'Remove' -and !$exists)) {throw 'Installation changed'}
    if ($Action -eq 'Remove' -and $old -and $old -ne $agent) {throw 'Another version owns startup'}
    if ($epfHash -and $Action -ne 'Remove') {
        Assert-AgentPath $epfSource
        Assert-AgentPath $epf
        if ((Get-FileHash -LiteralPath $epfSource).Hash -ne $epfHash -or
            ((Test-Path -LiteralPath $epf) -and (Get-FileHash -LiteralPath $epf).Hash -ne $epfHash)) {
            throw 'Unexpected EPF'
        }
    }
    if (Test-Path -LiteralPath $profileDir) {Invoke-LocalAgent $source '-check'}
    if ($exists) {
        # Refuse a locked executable before changing any shortcut.
        [IO.File]::Open($agent,'Open','Read','None').Dispose()
    }
    $changedLink=$false
    $installed=$false
    $copiedEPF=$false
    $backup=$null
    $upgraded=$false
    $failure=11
    try {
        if ($old -and ($old -ne $agent -or !$Startup -or $Action -eq 'Remove')) {
            if ((Get-StartupTarget) -ne $old) {throw 'Shortcut changed'}
            [IO.File]::Delete($link)
            $changedLink=$true
        }
        if ($Action -eq 'Remove') {
            $null=& $setup Check @options
            # Revocation is never undone by a rollback. Keep identity, journal and user files.
            if (!(Test-TrustState)) {$failure=14; throw 'Trust changed'}
            if ($Linked -or $Pending) {
                Invoke-LocalAgent $source '-revoke'
                if ((Test-Path -LiteralPath $peer) -or (Test-Path -LiteralPath $invitation)) {throw 'Incomplete revocation'}
            }
            $null=& $setup Remove @options
            return 0
        }
        if (!$exists -and $Action -eq 'Repair') {
            [IO.File]::Copy($source,$agent,$false)
            $installed=$true
        } elseif ($exists -and (Get-FileHash -LiteralPath $agent).Hash -ne $expected) {
            $backup=Join-Path $dir ('damaged-'+[guid]::NewGuid().ToString('N')+'.bak')
            $tmp=Join-Path $dir ([guid]::NewGuid().ToString('N')+'.tmp')
            [IO.File]::Copy($source,$tmp)
            try {
                if ((Get-FileHash -LiteralPath $tmp).Hash -ne $expected) {throw 'Copy mismatch'}
                [IO.File]::Replace($tmp,$agent,$backup)
            } finally {if (Test-Path -LiteralPath $tmp) {[IO.File]::Delete($tmp)}}
        }
        $state=& $setup Install @options
        if (!$state.Installed -or $state.Directory -ne $dir) {throw 'Not installed'}
        $installed=!$exists
        if ($epfHash) {
            if (!(Test-Path -LiteralPath $epf)) {
                [IO.File]::Copy($epfSource,$epf,$false)
                $copiedEPF=$true
            }
            Assert-AgentPath $epf
            if ((Get-FileHash -LiteralPath $epf).Hash -ne $epfHash) {throw 'EPF verification failed'}
        }
        if ($Startup -and !$state.StartupEnabled) {
            $changedLink=$true
            $null=& $setup EnableStartup @options
        }
        if ((Get-StartupTarget) -ne $(if ($Startup) {$agent} else {''})) {throw 'Unexpected startup'}
        if (!(Test-TrustState)) {$failure=14; throw 'Trust changed'}
        if ($Upgrade) {
            # The agent rechecks both identities and the original policy under
            # its own lock. Never send the key, policy or credentials to it.
            $proof="$SeenPeer -upgrade-policy $SeenPolicy -upgrade-terminal $SeenTerminal"
            $failure=15
            Invoke-LocalAgent $agent "-upgrade-pair $proof"
            $upgraded=$true
            $failure=11
            if (!(Test-TrustState -AfterUpgrade)) {$failure=14; throw 'Pair changed'}
        }
        if ($Linked -or $Pending) { Invoke-LocalAgent $agent '--tray' -Interactive }
        elseif ($pair) { Invoke-LocalAgent $agent '-pair' -Interactive }
        return 0
    } catch {
        if ($Stand) {[Console]::Error.WriteLine("service $($_.Exception.GetType().Name): $($_.ScriptStackTrace)")}
        # Restore the old grant before replacing the new executable. The
        # rollback refuses a changed or revoked peer and a modified policy.
        if ($upgraded) {
            try {
                Invoke-LocalAgent $agent "-rollback-pair $proof"
                if (!(Test-TrustState)) {throw 'Unconfirmed rollback'}
            } catch {$failure=16}
        }
        try {
            if ($changedLink) {
                if ((Get-StartupTarget) -eq $agent) {$null=& $setup DisableStartup @options}
                if ($old) {
                    $dst=[IO.File]::Open($link,'CreateNew','Write','None')
                    try {$dst.Write($oldBytes,0,$oldBytes.Length)} finally {$dst.Dispose()}
                    if ((Get-StartupTarget) -ne $old) {throw 'Restore failed'}
                }
            }
            if ($copiedEPF) {
                Assert-AgentPath $epf
                if ((Get-FileHash -LiteralPath $epf).Hash -eq $epfHash) {[IO.File]::Delete($epf)}
            }
            if ($installed) {$null=& $setup Remove @options}
            if ($backup -and (Test-Path -LiteralPath $backup)) {[IO.File]::Replace($backup,$agent,$null)}
        } catch {
            if ($Stand) {[Console]::Error.WriteLine("rollback $($_.Exception.GetType().Name): $($_.ScriptStackTrace)")}
            if ($failure -eq 16) {return 16}
            return 12
        }
        return $failure
    }
}

try {
    $outcome=Invoke-AgentService
    exit $outcome
} catch {
    if ($Stand) {[Console]::Error.WriteLine("preflight $($_.Exception.GetType().Name): $($_.ScriptStackTrace)")}
    exit 11
}
