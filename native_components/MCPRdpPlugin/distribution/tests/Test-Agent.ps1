# Only for two trusted local builds with the optional agent and isolated setup.
# Uses test folders instead of shell startup and the client's registry slot.
param([Parameter(Mandatory=$true)]$Previous,[Parameter(Mandatory=$true)]$Current)
$ErrorActionPreference='Stop'
Set-StrictMode -Version Latest
$base=Join-Path ([IO.Path]::GetTempPath()) ("rdp-kit-"+[guid]::NewGuid().ToString('N'))
$null=New-Item -ItemType Directory -Path $base
$null=New-Item -ItemType Directory -Path (Join-Path $base 'stand-shortcuts')
$options=@{Stand=$true;TestProfile=$base}
Write-Output "Isolated files in $base"

function Get-StandSuffix($kit) {
    $manifest=Get-Content -LiteralPath (Join-Path $kit 'manifest.json') -Raw -Encoding UTF8 | ConvertFrom-Json
    if (!$manifest.PSObject.Properties['rdp_environment'] -or $manifest.rdp_environment -eq 'standard') { return '' }
    if ($manifest.rdp_environment -eq 'dev') { return '-Dev' }
    throw 'Unexpected kit environment'
}
$suffix=Get-StandSuffix $Current
if ((Get-StandSuffix $Previous) -ne $suffix) { throw 'Expected two versions of the same environment' }

function Assert-Rejected([scriptblock]$Run,[string]$Expected) {
    try { $null=& $Run }
    catch {
        if ($_.Exception.Message -like "$Expected*") { return }
        throw
    }
    throw "Expected rejection: $Expected"
}
foreach ($side in 'PC','Terminal','Agent') {
    & "$PSScriptRoot\..\Test-Setup.ps1" -Previous $Previous -Current $Current -Side $side -TestProfile $base
}
$new=(Resolve-Path "$Current\Agent\Setup.ps1").Path
$old=(Resolve-Path "$Previous\Agent\Setup.ps1").Path
$shortcuts=Join-Path $base 'stand-shortcuts'
$linkPath=Join-Path $shortcuts "1C MCP Toolkit Agent$suffix-Stand.lnk"
$initial=& $new Install @options
if (!$initial.Installed -or $initial.StartupEnabled -or $initial.Journal -ne 'Absent' -or (Test-Path -LiteralPath $linkPath)) { throw 'Unexpected first install' }
foreach ($i in 1,2) {
    if (!(& $new EnableStartup @options).StartupEnabled) { throw 'Opt-in failed' }
    if (@(Get-ChildItem -LiteralPath $shortcuts -Force).Count -ne 1 -or !(Test-Path -LiteralPath $linkPath)) {
        throw 'Expected one shortcut in the stand'
    }
    $link=(New-Object -ComObject WScript.Shell).CreateShortcut($linkPath)
    if ($link.TargetPath -ne (Join-Path $initial.Directory 'toolkit-agent.exe') -or
        $link.WorkingDirectory -ne $initial.Directory -or $link.Arguments -cne '--tray' -or $link.WindowStyle -ne 1) {
        throw 'Unexpected shortcut target, directory, arguments or visibility'
    }
}
Assert-Rejected { & $old Install @options } 'Disable startup'
Assert-Rejected { & $new Remove @options } 'Disable startup'
$null=& $old DisableStartup @options
if (!(& $new Status @options).StartupEnabled) { throw 'Foreign startup changed' }
foreach ($i in 1,2) {
    if ((& $new DisableStartup @options).StartupEnabled) { throw 'Opt-out failed' }
    if (Test-Path -LiteralPath $linkPath) { throw 'Stand shortcut remains' }
}
$null=& $new Remove @options
Write-Output 'Agent startup opt-in, ownership and opt-out OK'

# The live check reads the same state column from a private, synthetic journal.
foreach ($side in 'PC','Agent') {
    $currentSetup=(Resolve-Path "$Current\$side\Setup.ps1").Path
    $priorSetup=(Resolve-Path "$Previous\$side\Setup.ps1").Path
    $profileDir=Join-Path $base "1C-MCP-Toolkit-RDP-$side$suffix"
    $null=New-Item -ItemType Directory -Path $profileDir
    $db=Join-Path $profileDir 'operations.db'
    $install=& $currentSetup Install @options
    if ($install.Journal -ne 'Clear') { throw 'Missing check for empty profile' }
    python -B -c "import sqlite3,sys; db=sqlite3.connect(sys.argv[1]); db.execute('CREATE TABLE operations (state TEXT)'); db.execute('INSERT INTO operations VALUES (?)',('unknown',)); db.commit()" $db
    if ($LASTEXITCODE) { throw 'Could not create fixture' }
    $hash=(Get-FileHash -LiteralPath $db).Hash
    Assert-Rejected { & $priorSetup Install @options } 'Agent check failed'
    Assert-Rejected { & $currentSetup Check @options } 'Agent check failed'
    Assert-Rejected { & $currentSetup Remove @options } 'Agent check failed'
    if (!(& $currentSetup Status @options).Installed -or (Get-FileHash -LiteralPath $db).Hash -ne $hash) {
        throw 'Setup changed files after an unresolved operation'
    }
    python -B -c "import sqlite3,sys; db=sqlite3.connect(sys.argv[1]); db.execute('UPDATE operations SET state=?',('succeeded',)); db.commit()" $db
    if ($LASTEXITCODE) { throw 'Could not update fixture' }
    $hash=(Get-FileHash -LiteralPath $db).Hash
    if ((& $currentSetup Check @options).Journal -ne 'Clear') { throw 'Incorrect check after review' }
    $null=& $priorSetup Install @options
    $null=& $currentSetup Remove @options
    $null=& $priorSetup Remove @options
    if ((Get-FileHash -LiteralPath $db).Hash -ne $hash) { throw 'Journal changed on rollback' }
    Write-Output "$side journal check, blocked switch, rollback and retention OK"
}
