# Only this isolated test build wraps the authorized file handler.
param([Parameter(Mandatory=$true)][string]$Destination)
$ErrorActionPreference='Stop'
$module=(Resolve-Path -LiteralPath "$PSScriptRoot\..\..").Path
$dest=(Resolve-Path -LiteralPath $Destination).Path
$original=Join-Path $module 'internal\rdpterminal\service_windows.go'
$src=[IO.File]::ReadAllText($original)
function Set-MeterSource([string]$before,[string]$after) {
    if ($script:src.Split([string[]]@($before),[StringSplitOptions]::None).Count -ne 2) {throw "Unexpected service source: $before"}
    $script:src=$script:src.Replace($before,$after)
}
Set-MeterSource '"toolkit-proxy/internal/rdpfiles"' ('"toolkit-proxy/internal/rdpfiles"'+[Environment]::NewLine+'"toolkit-proxy/testdata/resume_meter"')
Set-MeterSource 'type Service struct {' ('type Service struct {'+[Environment]::NewLine+'meter *resumemeter.Meter')
Set-MeterSource 'caps, e := rdplink.Caps(cfg.Allow)' @'
if !slices.Equal(cfg.Allow, []string{"upload","download"}) || cfg.Roots.Logs!="" {return nil, rdplink.ErrDenied}
meter, err := resumemeter.New(cfg.Roots.Send, cfg.Roots.Receive)
if err!=nil {return nil,err}
caps, e := rdplink.Caps(cfg.Allow)
'@
Set-MeterSource 'return &Service{profile: p,' 'return &Service{meter:meter,profile: p,'
Set-MeterSource 'return s.files.Handle(guarded, owner, b)' 'return s.meter.Handle(guarded, owner, b, s.files, c.Close)'
$tmp=Join-Path $dest ([IO.Path]::GetRandomFileName())
$null=New-Item -ItemType Directory -Path $tmp
$copy=Join-Path $tmp 'service_windows.go'
$overlay=Join-Path $tmp 'overlay.json'
$out=Join-Path $dest 'toolkit-agent-meter.exe'
if(Test-Path -LiteralPath $out){throw 'Choose a fresh output directory'}
[IO.File]::WriteAllText($copy,$src,[Text.UTF8Encoding]::new($false))
[IO.File]::WriteAllText($overlay,(@{Replace=@{$original=$copy}}|ConvertTo-Json),[Text.UTF8Encoding]::new($false))
Push-Location $module
try {
    go test ./testdata/resume_meter -count=1 -v
    if ($LASTEXITCODE) {throw 'Probe failed'}
    go build -trimpath -buildvcs=false -overlay $overlay -o $out ./cmd/toolkit-agent
    if ($LASTEXITCODE) {throw 'Build failed'}
    (Get-FileHash -LiteralPath $out).Hash
} finally {Pop-Location}
