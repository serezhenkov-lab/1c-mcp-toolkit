# Publish a portable copy only. Never run the terminal installer on the PC.
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$InstallRoot,
    [string]$NewInstallation,
    [string]$BuildDirectory = (Join-Path $PSScriptRoot '..\..\..\build'),
    [switch]$PreserveInstalledEpf
)
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
Add-Type -AssemblyName System.IO.Compression.FileSystem
Add-Type -AssemblyName System.IO.Compression

function Assert-RegularPath([string]$Path, [bool]$Directory) {
    $item = Get-Item -LiteralPath $Path -Force
    if ($item.PSIsContainer -ne $Directory -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw "Unexpected path type: $Path"
    }
}

function Assert-Digest([string]$Path, [string]$Expected) {
    Assert-RegularPath $Path $false
    if ($Expected -notmatch '^[a-f0-9]{64}$' -or (Get-FileHash -LiteralPath $Path).Hash -ne $Expected) {
        throw "SHA-256 mismatch: $Path"
    }
}

function Read-KitText($Zip, [string]$Name) {
    $reader = [IO.StreamReader]::new($Zip.GetEntry($Name).Open())
    try { $reader.ReadToEnd() } finally { $reader.Dispose() }
}

$root = (Get-Item -LiteralPath $InstallRoot -Force).FullName
Assert-RegularPath $root $true
$record = Join-Path $root 'installation.json'
Assert-RegularPath $record $false
$source = if ($NewInstallation) { $NewInstallation } else { $record }
Assert-RegularPath $source $false
$metadata = [IO.File]::ReadAllBytes((Get-Item -LiteralPath $source).FullName)
$installed = [Text.Encoding]::UTF8.GetString($metadata).TrimStart([char]0xfeff) | ConvertFrom-Json
$release = $installed.release_update
$kit = $release.kit
if ($kit -cnotmatch '^[0-9]{2}\.[A-Z][0-9]{2}\.[A-Z][0-9]{2}-[a-f0-9]{16}$' -or
    $release.archive -cne "Toolkit-RDP-$kit-win-x64.zip") { throw 'Expected the installed standard RDP kit' }
$archive = Join-Path $BuildDirectory $release.archive
$target = Join-Path $root 'Agent'
$names = @('Setup.ps1','toolkit-agent.exe')
$stage = Join-Path $root ('.agent-' + [guid]::NewGuid().ToString('N'))
$backup = $null
$created = $false
$hashes = @{}
function Publish-InstallationRecord {
    if (!$NewInstallation) { return }
    # The release updater already backed up the old record. Replace it last.
    $pending = Join-Path $root ('.installation-' + [guid]::NewGuid().ToString('N'))
    try {
        [IO.File]::WriteAllBytes($pending, $metadata)
        [IO.File]::Replace($pending, $record, [System.Management.Automation.Language.NullString]::Value)
    } finally { [IO.File]::Delete($pending) }
}

$stream = [IO.File]::OpenRead($archive)
try {
    if ((Get-FileHash -InputStream $stream -Algorithm SHA256).Hash -ne $release.sha256) {
        throw 'Archive differs from installation.json'
    }
    $stream.Position = 0
    $zip = [IO.Compression.ZipArchive]::new($stream)
    try {
        $manifest = (Read-KitText $zip 'manifest.json') | ConvertFrom-Json
        if ($manifest.release -cne $kit -or $manifest.rdp_environment -cne 'standard' -or
            $manifest.epf_version -cne $installed.active_proxy.version) { throw 'Wrong kit version or environment' }
        $epf = 'Terminal/MCPToolkit__' + $manifest.epf_version.Replace('.','_') + '.epf'
        Assert-Digest (Join-Path $root 'toolkit-proxy.exe') $manifest.sha256.'PC/toolkit-proxy.exe'
        if ($PreserveInstalledEpf) {
            # A separately installed EPF must be the same recorded upgrade
            # before and after this proxy update. Verify both versions on disk.
            $current = [IO.File]::ReadAllText($record) | ConvertFrom-Json
            $version = $current.epf_update.version
            if ($version -cnotmatch '^[0-9]{2}\.[A-Z][0-9]{2}\.[A-Z][0-9]{2}$' -or
                $current.active_proxy.version -cne $manifest.epf_version -or $version -ceq $manifest.epf_version) {
                throw 'Unexpected EPF upgrade'
            }
            $file = 'MCPToolkit__' + $version.Replace('.','_') + '.epf'
            foreach ($meta in $current,$installed) {
                if ($meta.epf_update.version -cne $version -or $meta.epf_update.versioned_file -cne $file -or
                    $meta.epf_sha256 -ne $current.epf_sha256 -or $meta.epf_update.previous_sha256 -ne $manifest.sha256.$epf) {
                    throw 'Existing EPF upgrade differs'
                }
            }
            Assert-Digest (Join-Path $root ([IO.Path]::GetFileName($epf))) $manifest.sha256.$epf
            Assert-Digest (Join-Path $root $file) $current.epf_sha256
            Assert-Digest (Join-Path $root 'MCP_Toolkit.epf') $current.epf_sha256
        } else {
            Assert-Digest (Join-Path $root 'MCP_Toolkit.epf') $manifest.sha256.$epf
        }
        $checks = (Read-KitText $zip 'SHA256SUMS') -split '\r?\n'
        $entries = @($zip.Entries | Where-Object { $_.FullName -like 'Agent/*' -and $_.Name })
        if ($entries.Count -ne $names.Count) { throw 'Unexpected Agent package contents' }
        foreach ($name in $names) {
            $lines = @($checks | Where-Object { $_.EndsWith("  Agent/$name") })
            if ($lines.Count -ne 1 -or !$zip.GetEntry("Agent/$name")) { throw "Missing or ambiguous Agent/$name" }
            $hashes[$name] = $lines[0].Split(' ')[0]
        }
        if ($hashes['toolkit-agent.exe'] -ne $manifest.sha256.'Agent/toolkit-agent.exe') { throw 'Agent hash mismatch' }
        if (Test-Path -LiteralPath $target) {
            Assert-RegularPath $target $true
            $current = @(Get-ChildItem -LiteralPath $target -Force)
            foreach ($item in $current) {
                Assert-RegularPath $item.FullName $false
                if ($item.Name -notin $names) { throw "Extra file in Agent: $($item.Name)" }
            }
            if ($current.Count -eq $names.Count -and !@($current | Where-Object {
                (Get-FileHash -LiteralPath $_.FullName).Hash -ne $hashes[$_.Name]
            }).Count) {
                Publish-InstallationRecord
                return [pscustomobject]@{ Kit=$kit; Directory=$target; Changed=$false; Backup=$null }
            }
        }
        $null = New-Item -ItemType Directory -Path $stage
        $created = $true
        foreach ($name in $names) {
            $path = Join-Path $stage $name
            [IO.Compression.ZipFileExtensions]::ExtractToFile($zip.GetEntry("Agent/$name"), $path)
            Assert-Digest $path $hashes[$name]
        }
        if (Test-Path -LiteralPath $target) {
            $backups = Join-Path $root '.backups'
            if (!(Test-Path -LiteralPath $backups)) { $null = New-Item -ItemType Directory -Path $backups }
            Assert-RegularPath $backups $true
            $backup = Join-Path $backups ('Agent-' + [guid]::NewGuid().ToString('N'))
            [IO.Directory]::Move($target, $backup)
        }
        try {
            [IO.Directory]::Move($stage, $target)
            try { Publish-InstallationRecord } catch {
                [IO.Directory]::Move($target, $stage)
                throw
            }
        } catch {
            if ($backup) { [IO.Directory]::Move($backup, $target) }
            throw
        }
        [pscustomobject]@{ Kit=$kit; Directory=$target; Changed=$true; Backup=$backup }
    } finally { $zip.Dispose() }
} finally {
    $stream.Dispose()
    if ($created -and (Test-Path -LiteralPath $stage)) {
        foreach ($name in $names) { [IO.File]::Delete((Join-Path $stage $name)) }
        [IO.Directory]::Delete($stage)
    }
}
