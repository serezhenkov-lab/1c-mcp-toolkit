# Test with two synthetic ZIPs. The payloads are plain text and never run.
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
Add-Type -AssemblyName System.IO.Compression.FileSystem
Add-Type -AssemblyName System.IO.Compression
$sync = Join-Path $PSScriptRoot '..\Sync-WorkingAgent.ps1'
$base = Join-Path ([IO.Path]::GetTempPath()) ('working-kit-' + [guid]::NewGuid().ToString('N'))
$root = Join-Path $base 'working copy'
$options = @{InstallRoot=$root; BuildDirectory=$base}
$null = New-Item -ItemType Directory -Path $root
$pending = Join-Path $base 'new-installation.json'
$record = Join-Path $root 'installation.json'
$agent = Join-Path $root 'Agent'
function Write-Fixture([string]$Version) {
    $kit = "$Version-0123456789abcdef"
    $source = Join-Path $base $kit
    $null = New-Item -ItemType Directory -Path "$source\Agent"
    $hashes = @{}
    $epf = 'Terminal/MCPToolkit__' + $Version.Replace('.','_') + '.epf'
    foreach ($name in 'Setup.ps1','toolkit-agent.exe') {
        [IO.File]::WriteAllText("$source\Agent\$name", "$Version $name")
        $hashes["Agent/$name"] = (Get-FileHash -LiteralPath "$source\Agent\$name").Hash
    }
    foreach ($name in 'toolkit-proxy.exe','MCP_Toolkit.epf') {
        [IO.File]::WriteAllText("$root\$name", "$Version $name")
    }
    $hashes['PC/toolkit-proxy.exe'] = (Get-FileHash "$root\toolkit-proxy.exe").Hash
    $hashes[$epf] = (Get-FileHash "$root\MCP_Toolkit.epf").Hash
    $lines = foreach ($key in $hashes.Keys) { "$($hashes[$key])  $key" }
    [IO.File]::WriteAllLines("$source\SHA256SUMS", [string[]]$lines)
    $manifest = @{release=$kit; rdp_environment='standard'; epf_version=$Version; sha256=$hashes}
    [IO.File]::WriteAllText("$source\manifest.json", ($manifest | ConvertTo-Json))
    $archive = "Toolkit-RDP-$kit-win-x64.zip"
    # Match package.py's forward slashes even on .NET Framework.
    $zip = [IO.Compression.ZipFile]::Open("$base\$archive", 'Create')
    try {
        foreach ($entry in 'manifest.json','SHA256SUMS','Agent/Setup.ps1','Agent/toolkit-agent.exe') {
            $null = [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip, "$source\$entry", $entry)
        }
    } finally { $zip.Dispose() }
    $release = @{archive=$archive; kit=$kit; sha256=(Get-FileHash "$base\$archive").Hash}
    $meta = @{active_proxy=@{version=$Version}; release_update=$release}
    [IO.File]::WriteAllText($pending, ($meta | ConvertTo-Json))
}
function Assert-WorkingCopy([string]$Version, [string]$Directory=$agent) {
    foreach ($name in 'Setup.ps1','toolkit-agent.exe') {
        if ([IO.File]::ReadAllText("$Directory\$name") -cne "$Version $name") { throw 'Mixed agent files' }
    }
}
function Assert-Refused([string]$Message) {
    try { & $sync @options -NewInstallation $pending }
    catch {
        if ($_.Exception.Message -like "$Message*") { return }
        throw
    }
    throw "Expected rejection: $Message"
}
Write-Fixture '26.D28.S18'
Copy-Item -LiteralPath $pending -Destination $record
if (!(& $sync @options).Changed) { throw 'First copy missing' }
Assert-WorkingCopy '26.D28.S18'
if ((& $sync @options).Changed) { throw 'Unnecessary update' }
$original = (Get-FileHash $record).Hash
Write-Fixture '26.D29.A01'
$newRecord = [IO.File]::ReadAllText($pending)
[IO.File]::WriteAllText($pending, ($newRecord -replace '[a-fA-F0-9]{64}', ('0'*64)))
Assert-Refused 'Archive differs'
[IO.File]::WriteAllText($pending, $newRecord)
[IO.File]::WriteAllText("$root\MCP_Toolkit.epf",'wrong EPF')
Assert-Refused 'SHA-256 mismatch'
[IO.File]::WriteAllText("$root\MCP_Toolkit.epf",'26.D29.A01 MCP_Toolkit.epf')
[IO.File]::WriteAllText("$agent\keep.txt",'user file')
Assert-Refused 'Extra file'
[IO.File]::Move("$agent\keep.txt", "$base\keep.txt")
$locked = [IO.File]::OpenRead($record)
try {
    $refused = $false
    try { & $sync @options -NewInstallation $pending }
    catch [System.Management.Automation.MethodInvocationException] {
        if ($_.Exception.InnerException -isnot [IO.IOException]) { throw }
        $refused = $true
    }
    if (!$refused) { throw 'Published with locked installation record' }
} finally { $locked.Dispose() }
Assert-WorkingCopy '26.D28.S18'
if ((Get-FileHash $record).Hash -ne $original) { throw 'Record changed on failure' }
$result = & $sync @options -NewInstallation $pending
Assert-WorkingCopy '26.D28.S18' $result.Backup
Assert-WorkingCopy '26.D29.A01'
if ((Get-FileHash $record).Hash -ne (Get-FileHash $pending).Hash) { throw 'New record missing' }
if ((& $sync @options -NewInstallation $pending).Changed) { throw 'Duplicate backup' }
Copy-Item -LiteralPath "$root\MCP_Toolkit.epf" -Destination "$root\MCPToolkit__26_D29_A01.epf"
$upgrade = @{version='26.D29.J56'; versioned_file='MCPToolkit__26_D29_J56.epf'; previous_sha256=(Get-FileHash "$root\MCP_Toolkit.epf").Hash}
[IO.File]::WriteAllText("$root\MCP_Toolkit.epf",'independent update')
Copy-Item -LiteralPath "$root\MCP_Toolkit.epf" -Destination "$root\MCPToolkit__26_D29_J56.epf"
$meta = $newRecord | ConvertFrom-Json
$meta | Add-Member -NotePropertyName epf_update -NotePropertyValue $upgrade
$meta | Add-Member -NotePropertyName epf_sha256 -NotePropertyValue (Get-FileHash "$root\MCP_Toolkit.epf").Hash
foreach ($path in $pending,$record) { [IO.File]::WriteAllText($path, ($meta | ConvertTo-Json)) }
Assert-Refused 'SHA-256 mismatch'
$options.PreserveInstalledEpf = $true
if ((& $sync @options -NewInstallation $pending).Changed) { throw 'Unexpected update' }
$upgrade.previous_sha256 = '0'*64
[IO.File]::WriteAllText($pending, ($meta | ConvertTo-Json))
Assert-Refused 'Existing EPF upgrade differs'
Copy-Item -LiteralPath $record -Destination $pending -Force
foreach ($name in 'MCP_Toolkit.epf','MCPToolkit__26_D29_J56.epf','MCPToolkit__26_D29_A01.epf') {
    $path = Join-Path $root $name
    $saved = [IO.File]::ReadAllBytes($path)
    [IO.File]::WriteAllText($path,'wrong EPF')
    Assert-Refused 'SHA-256 mismatch'
    [IO.File]::WriteAllBytes($path,$saved)
}
Write-Output 'PASS: preserved independent EPF, rejected changed metadata or files'
Write-Output 'PASS: initial copy, repeat, archive/EPF mismatch, user files, rollback, update, backup and record'
