$port = if ($LocalTest) { 49610 } else { 49611 }
$flight = $run.mode -eq 'inflight'
$disk = $run.mode -in 'crash','timeout'
if ([bool]$DiskTest -ne $disk) { throw 'Check -DiskTest and run mode' }
if ([bool]$DisconnectOnce -ne ($flight -and $remote)) { throw 'Check -DisconnectOnce and run mode' }
if ($disk) { [IO.File]::WriteAllText("$work\inflight61.flag",$run.id) }
if ($flight) {
    if ($remote -and $env:SESSIONNAME -notlike 'RDP-*') { throw 'Expected an RDP session' }
    [IO.File]::WriteAllText("$work\inflight61.flag",$run.id)
    if ($remote) {
        Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
public static class Cut61 {
    [DllImport("wtsapi32.dll",SetLastError=true)]
    static extern bool WTSDisconnectSession(IntPtr server,uint session,bool wait);
    public static bool Current() { return WTSDisconnectSession(IntPtr.Zero,uint.MaxValue,true); }
}
'@
    }
}
$arguments = @('ENTERPRISE','/F',('"' + $work + '"'),'/N','MVPTester','/Execute',('"' + $work + '\Toolkit.epf"'),
    '/C',('"startup;mode=embedded;port=' + $port + '"'),
    '/DisableStartupDialogs','/DisableStartupMessages','/Out',('"' + $work + '\form.log"'))
$ready = @{id=$run.id; version=$version; remote=$remote; userChecked=$true} | ConvertTo-Json -Compress
if (!$LocalTest) {
    # No hello on this separate channel. The DLL will not open the host pipe.
    Add-Type -TypeDefinition @'
using System;
using System.Diagnostics;
using System.Runtime.InteropServices;
public static class Idle61 {
    [DllImport("wtsapi32.dll",ExactSpelling=true,SetLastError=true)]
    static extern IntPtr WTSVirtualChannelOpenEx(uint session,string name,uint flags);
    [DllImport("wtsapi32.dll",SetLastError=true)]
    static extern bool WTSVirtualChannelRead(IntPtr h,int timeout,[Out] byte[] buf,int size,out int n);
    [DllImport("wtsapi32.dll")]
    static extern bool WTSVirtualChannelClose(IntPtr h);
    public static string Probe() {
        IntPtr h=WTSVirtualChannelOpenEx(uint.MaxValue,"MCPQ61",1);
        if(h==IntPtr.Zero) return "open-error " + Marshal.GetLastWin32Error();
        try {
            byte[] buf=new byte[2048];
            int n;
            var t=Stopwatch.StartNew();
            bool ok=WTSVirtualChannelRead(h,200,buf,buf.Length,out n);
            int err=ok ? 0 : Marshal.GetLastWin32Error();
            return String.Format("idle200 ok={0} win32={1} bytes={2} elapsed_ms={3}",ok,err,n,t.ElapsedMilliseconds);
        } finally { WTSVirtualChannelClose(h); }
    }
}
'@
    $probe = [Idle61]::Probe()
    Write-Host $probe
    [IO.File]::WriteAllText("$root\$($run.id)\idle.txt",$probe)
    if ($probe.StartsWith('open-error')) { throw 'Check the MCPQ61 plugin in the new mstsc process' }
}
[IO.File]::WriteAllText("$root\ready.tmp",$ready)
[IO.File]::Move("$root\ready.tmp","$root\ready.json")
$env:MCPQ61_RECEIPT = Join-Path $work 'forwarded-41.txt'
$env:MCPQ61_MODE = [string]$run.mode
if ($run.mode -and !$flight -and !$disk) {
    Add-Type -TypeDefinition @'
using System;
using System.Diagnostics;
using System.Runtime.InteropServices;
public static class Window61 {
    [DllImport("kernel32.dll")] public static extern ulong GetTickCount64();
    delegate bool Visit(IntPtr w,IntPtr p);
    [DllImport("user32.dll")] static extern bool EnumWindows(Visit cb,IntPtr p);
    [DllImport("user32.dll")] static extern uint GetWindowThreadProcessId(IntPtr w,out uint pid);
    [DllImport("user32.dll")] static extern bool GetWindowRect(IntPtr w,out Rect r);
    struct Rect { public int left,top,right,bottom; }
    public static IntPtr Largest(int pid) {
        long best=0;
        IntPtr found=IntPtr.Zero;
        EnumWindows(delegate(IntPtr w,IntPtr p) {
            uint owner;
            Rect r;
            GetWindowThreadProcessId(w,out owner);
            if(owner==pid && GetWindowRect(w,out r)) {
                long area=(long)(r.right-r.left)*(r.bottom-r.top);
                if(area>best) { best=area; found=w; }
            }
            return true;
        },IntPtr.Zero);
        return found;
    }
    [DllImport("user32.dll",CharSet=CharSet.Unicode)]
    static extern IntPtr SendMessageTimeout(IntPtr w,uint msg,UIntPtr a,IntPtr b,uint flags,uint timeout,out UIntPtr result);
    public static double Probe(IntPtr w) {
        UIntPtr result;
        var clock=Stopwatch.StartNew();
        if(SendMessageTimeout(w,0,UIntPtr.Zero,IntPtr.Zero,2,250,out result)==IntPtr.Zero) return -1;
        return clock.Elapsed.TotalMilliseconds;
    }
}
'@
    $samples = New-Object Collections.ArrayList
}
$form = Start-Process -FilePath $exe -WindowStyle Hidden -PassThru -ArgumentList $arguments
try {
    $clock = [Diagnostics.Stopwatch]::StartNew()
    if ($flight -or $disk) {
        while (![IO.File]::Exists("$work\saved.json")) {
            if ($form.HasExited -or $clock.Elapsed.TotalSeconds -gt 100 -or [IO.File]::Exists("$root\stop")) { throw 'No saved result' }
            Start-Sleep -Milliseconds 100
        }
        $saved = Get-Content -LiteralPath "$work\saved.json" -Raw -Encoding utf8 | ConvertFrom-Json
        $body = $saved.body.TrimStart([char]0xfeff) | ConvertFrom-Json
        $executions = @(Get-ChildItem -LiteralPath $work -Filter 'exec61-*.txt').Count
        if ($executions -ne 1 -or !$body.success -or $body.data.Count -ne 1 -or $body.data[0].'Ответ' -ne 42) {
            throw "Expected one correct result before disconnect, count=$executions"
        }
        $runDir = "$root\$($run.id)"
        $hash = (Get-FileHash -LiteralPath "$work\saved.json").Hash
        $proof = @{id=$saved.id;hash=$hash;executions=$executions;pid=$form.Id} | ConvertTo-Json -Compress
        if ($form.HasExited -or [IO.File]::Exists("$root\stop")) { throw 'Stand stopped' }
        [IO.File]::WriteAllText("$runDir\prepared.tmp",$proof)
        [IO.File]::Move("$runDir\prepared.tmp","$runDir\prepared.json")
        if ($disk -and $run.mode -eq 'crash') {
            # Only the Process returned by our own Start-Process for this disposable base.
            if ($form.HasExited -or $form.ProcessName -ne '1cv8c' -or
                $form.SessionId -ne [Diagnostics.Process]::GetCurrentProcess().SessionId -or
                [IO.File]::ReadAllText("$work\inflight61.flag") -ne $run.id) { throw 'Wrong process' }
            $form.Kill()
            if (!$form.WaitForExit(10000)) { throw 'Failed to terminate the test process' }
            Write-Host 'Test client terminated after disk save. Starting recovery.'
            $env:MCPQ61_MODE='restore'
            $form=Start-Process -FilePath $exe -WindowStyle Hidden -PassThru -ArgumentList $arguments
        }
        if ($run.mode -eq 'timeout') { Write-Host 'Result saved, waiting for GoProxy timeout (180 s)' }
        if ($remote -and $DisconnectOnce) {
            if (![Cut61]::Current()) { throw 'WTSDisconnectSession failed' }
        }
        while (![IO.File]::Exists($env:MCPQ61_RECEIPT)) {
            if ($form.HasExited -or $clock.Elapsed.TotalSeconds -gt 310 -or
                ($disk -and [IO.File]::Exists("$root\stop"))) { throw 'No acknowledgement' }
            Start-Sleep -Milliseconds 200
        }
        $end = @{id=[IO.File]::ReadAllText($env:MCPQ61_RECEIPT);hash=(Get-FileHash "$work\saved.json").Hash;
            executions=@(Get-ChildItem -LiteralPath $work -Filter 'exec61-*.txt').Count;pid=$form.Id}
        [IO.File]::WriteAllText("$runDir\confirmed.json",($end | ConvertTo-Json -Compress))
        Write-Host 'Recovery acknowledged'
        return
    }
    $limitSec = if ($run.mode) { 600 } else { 300 }
    $nextCheck = 0
    while (!$form.HasExited -and $clock.Elapsed.TotalSeconds -lt $limitSec) {
        if ($run.mode) {
            $w = [Window61]::Largest($form.Id)
            if ($w -ne [IntPtr]::Zero) {
                $tick = [Window61]::GetTickCount64()
                $ms = [Window61]::Probe($w)
                [void]$samples.Add([pscustomobject]@{tick=$tick;ms=$ms})
            }
            if ($clock.ElapsedMilliseconds -lt $nextCheck) { Start-Sleep -Milliseconds 200; continue }
            $nextCheck = $clock.ElapsedMilliseconds + 2000
        }
        if ([IO.File]::Exists("$root\stop")) {
            if ($run.mode) {
                [IO.File]::WriteAllText("$root\$($run.id)\ui.json",(ConvertTo-Json -InputObject $samples.ToArray() -Compress))
            }
            if ($remote -and $null -eq $run.series -and [IO.File]::Exists("$root\$($run.id)\sdk-complete")) {
                $limit = [Diagnostics.Stopwatch]::StartNew()
                while (![IO.File]::Exists($env:MCPQ61_RECEIPT) -and $limit.Elapsed.TotalSeconds -lt 17) {
                    Start-Sleep -Milliseconds 100
                }
                if (![IO.File]::Exists($env:MCPQ61_RECEIPT)) { throw 'No forwarded:41 confirmation from 1C' }
                Copy-Item -LiteralPath $env:MCPQ61_RECEIPT -Destination "$root\$($run.id)\forwarded-41.txt"
                Write-Host 'Confirmed forwarded:41'
            }
            Write-Host "Test ended. Work directory: $work"
            return
        }
        if (!$run.mode) { Start-Sleep -Seconds 2 }
    }
    throw "Test stopped. Check $work\form.log"
} finally {
    if (!$form.HasExited) { Stop-Process -InputObject $form -Force }
    if (!$form.WaitForExit(10000)) { throw 'Stand client did not exit' }
    [IO.File]::WriteAllText("$root\$($run.id)\closed",'ok')
}
