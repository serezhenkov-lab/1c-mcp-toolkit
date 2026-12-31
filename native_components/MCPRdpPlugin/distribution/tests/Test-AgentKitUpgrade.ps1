# PowerShell 7. No code from either archive is executed. Nothing is registered or installed.
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$Candidate,
    [Parameter(Mandatory)][ValidatePattern('^[A-Fa-f0-9]{64}$')][string]$SHA256
)
$ErrorActionPreference='Stop'
Set-StrictMode -Version Latest
$repo=(Get-Item -LiteralPath "$PSScriptRoot\..\..\..\..").FullName
$sync=Join-Path $PSScriptRoot '..\Sync-WorkingAgent.ps1'
$previous=Join-Path $repo 'build\Toolkit-RDP-26.D28.S18-d669357e98eef4b5-win-x64.zip'
$previousHash='db39976fd65c7084ce1c05a8dabb1f58c7f50d35d6d0e0eb87f7bd5c61da9be5'
$pins=Get-Content -Raw -LiteralPath "$repo\go-proxy\internal\rdplaunch\standard_release.json" | ConvertFrom-Json
$exe='PC/toolkit-proxy.exe'
$dll='PC/MCPRdpPlugin.dll'
$agent='Agent/toolkit-agent.exe'
$set='Agent/Setup.ps1'
if ((Get-Item -LiteralPath "$repo\.local").Attributes -band [IO.FileAttributes]::ReparsePoint) {throw 'Unexpected stand root'}
$base=(New-Item -ItemType Directory -Path "$repo\.local\upgrade-$([guid]::NewGuid().ToString('N'))").FullName
$copy=(New-Item -ItemType Directory -Path "$base\portable").FullName
$record=Join-Path $copy 'installation.json'

function Read-VerifiedKit([string]$ZipPath,[string]$Expected,[string]$Slot) {
    $version='26.D28.S18'
    $expectedEPF='92ee56c69d072fd32fa027bce7c85161452b67ddd136550f76e0c5ffc6ac7a9d'
    $expectedTransport='c7fff12a5a411bbbd9824e04de48a6195a268c9092a94acc1ba83bbd942bbc90'
    if ($Slot -eq 'candidate') {
        $version=$pins.epf_version
        $expectedEPF=$pins.epf_sha256
        $expectedTransport=$pins.embedded_transport_sha256
    }
    $epf='Terminal/MCPToolkit__' + $version.Replace('.','_') + '.epf'
    $files=@{ $exe='toolkit-proxy.exe'; $dll='MCPRdpPlugin.dll'; $epf='MCP_Toolkit.epf' }
    $source=(Get-Item -LiteralPath $ZipPath).FullName
    $dest=(New-Item -ItemType Directory -Path (Join-Path $base $Slot)).FullName
    $name=Split-Path $source -Leaf
    $archive=Join-Path $dest $name
    [IO.File]::Copy($source,$archive)
    if ((Get-FileHash -LiteralPath $archive).Hash -ne $Expected) {throw 'ZIP mismatch'}
    $zip=[IO.Compression.ZipFile]::OpenRead($archive)
    try {
        $lines=[IO.StreamReader]::new($zip.GetEntry('SHA256SUMS').Open())
        try {$sums=$lines.ReadToEnd().Split([char]10)} finally {$lines.Dispose()}
        $hashes=@{}
        foreach ($line in $sums) {
            if (!$line) {continue}
            if ($line -cnotmatch '^([a-f0-9]{64})  (.+)$' -or $hashes.ContainsKey($Matches[2])) {throw 'Unexpected SHA256SUMS'}
            $hashes[$Matches[2]]=$Matches[1]
        }
        if ($hashes.Count+1 -ne $zip.Entries.Count) {throw 'Incomplete list'}
        $reader=[IO.StreamReader]::new($zip.GetEntry('manifest.json').Open())
        try {$manifest=$reader.ReadToEnd() | ConvertFrom-Json} finally {$reader.Dispose()}
        if ($manifest.release -cnotmatch ('^'+[regex]::Escape($version)+'-[0-9a-f]{16}$')) {throw 'Unexpected release name'}
        $wizard="Toolkit-Agent-$($manifest.release)-Setup.exe"
        $allowed=@('README.md','LICENSE','manifest.json','Answer42-MIT.txt','VERSION.txt',
            'RDP_AGENT.md','RDP_MONITOR.md','PC/Setup.ps1','Terminal/Setup.ps1',
            'PC/config.example.json','PC/config.channels.example.json',$exe,$dll,$epf,$agent,$set)
        if ($Slot -eq 'candidate') {
            $allowed+=@('Connect-Agent.ps1','CONNECT.md','AGENT_SETUP.md',$wizard)
        }
        if (Compare-Object -ReferenceObject $allowed -DifferenceObject @($hashes.Keys) -CaseSensitive) {
            throw 'Unexpected package content'
        }
        foreach ($key in $hashes.Keys) {
            $inputStream=$zip.GetEntry($key).Open()
            try {
                if ((Get-FileHash -InputStream $inputStream).Hash -ne $hashes[$key]) {throw "Mismatch $key"}
            } finally {$inputStream.Dispose()}
        }
        if ($manifest.rdp_environment -ne 'standard' -or $manifest.epf_version -cne $version -or
            $manifest.embedded_transport_sha256 -ne $expectedTransport -or
            $name -cne "Toolkit-RDP-$($manifest.release)-win-x64.zip" -or $hashes[$epf] -ne $expectedEPF) {
            throw 'Wrong environment, EPF or release'
        }
        foreach ($key in $exe,$dll,$agent,$epf) {
            if (!$hashes[$key] -or $manifest.sha256.$key -ne $hashes[$key]) {throw 'Manifest mismatch'}
        }
        foreach ($key in $files.Keys) {
            [IO.Compression.ZipFileExtensions]::ExtractToFile($zip.GetEntry($key),(Join-Path $dest $files[$key]))
        }
        $dllText=[Text.Encoding]::ASCII.GetString([IO.File]::ReadAllBytes((Join-Path $dest $files[$dll])))
        if (!$dllText.Contains($hashes[$exe].ToUpperInvariant()) -or $dllText.Contains("MCPDEV1")) {throw 'DLL mismatch'}
        if ($Slot -eq 'candidate') {
            if (!$hashes[$wizard] -or !$hashes['AGENT_SETUP.md']) {throw 'Missing wizard or instructions'}
            foreach ($example in 'config.example.json','config.channels.example.json') {
                if ($hashes["PC/$example"] -ne (Get-FileHash -LiteralPath "$PSScriptRoot\..\$example").Hash) {
                    throw 'Configuration does not match the shipped examples'
                }
            }
            [IO.Compression.ZipFileExtensions]::ExtractToFile($zip.GetEntry($wizard),(Join-Path $dest $wizard))
        }
        $info=@{active_proxy=@{version=$manifest.epf_version};
                release_update=@{kit=$manifest.release;archive=$name;sha256=$Expected}}
        $json=Join-Path $dest 'installation.json'
        [IO.File]::WriteAllText($json,($info | ConvertTo-Json))
        return [pscustomobject]@{Path=$dest;Record=$json;Hashes=$hashes;Files=$files;DLL=$dllText;Wizard=$hashes[$wizard]}
    } finally {$zip.Dispose()}
}

function Assert-PortableKit($Kit) {
    foreach ($key in $Kit.Files.Keys) {
        if ((Get-FileHash -LiteralPath (Join-Path $copy $Kit.Files[$key])).Hash -ne $Kit.Hashes[$key]) {throw "Portable mismatch $key"}
    }
    foreach ($key in $agent,$set) {
        if ((Get-FileHash -LiteralPath (Join-Path $copy $key)).Hash -ne $Kit.Hashes[$key]) {throw "Agent mismatch $key"}
    }
    if ((Get-FileHash -LiteralPath $record).Hash -ne (Get-FileHash -LiteralPath $Kit.Record).Hash) {throw 'Record mismatch'}
}
function Publish-PortableKit($Kit,[string]$SaveAs) {
    if ($SaveAs) {[IO.File]::Copy($record,(Join-Path $base $SaveAs))}
    foreach ($name in $Kit.Files.Values) {[IO.File]::Copy((Join-Path $Kit.Path $name),(Join-Path $copy $name),$true)}
    $result=& $sync -BuildDirectory $Kit.Path -InstallRoot $copy -NewInstallation $Kit.Record
    Assert-PortableKit $Kit
    return $result
}

$old=Read-VerifiedKit $previous $previousHash 'old'
$new=Read-VerifiedKit $Candidate $SHA256 'candidate'
if ($old.DLL.Contains($new.Hashes[$exe].ToUpperInvariant()) -or $new.DLL.Contains($old.Hashes[$exe].ToUpperInvariant())) {
    throw 'Unexpectedly accepted mixed binaries'
}
[IO.File]::Copy($old.Record,$record)
$null=Publish-PortableKit $old ''
$change=Publish-PortableKit $new 'before.json'
if (!$change.Changed -or (Get-FileHash -LiteralPath "$base\before.json").Hash -ne (Get-FileHash -LiteralPath $old.Record).Hash) {throw 'Missing old record'}
foreach ($key in $agent,$set) {
    if ((Get-FileHash -LiteralPath (Join-Path $change.Backup (Split-Path $key -Leaf))).Hash -ne $old.Hashes[$key]) {throw 'Missing old agent'}
}
if ((& $sync -BuildDirectory $new.Path -InstallRoot $copy).Changed) {throw 'Non-idempotent update'}
$rollback=Publish-PortableKit $old 'candidate.json'
if (!$rollback.Changed) {throw 'Rollback did not switch versions'}
[pscustomobject]@{Result='PASS';Installers=$new.Wizard;Stand=$base;Checksums=$new.Hashes.Count}
