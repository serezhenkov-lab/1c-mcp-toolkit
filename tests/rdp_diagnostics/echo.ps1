# Windows PowerShell 5.1. Copy to a writable directory on the redirected drive.
param([switch]$SelfTest)
$ErrorActionPreference = 'Stop'
Add-Type -TypeDefinition @'
using System;
using System.Diagnostics;
using System.ComponentModel;
using System.Runtime.InteropServices;

public static class RdpEcho {
    [DllImport("wtsapi32.dll", SetLastError=true, ExactSpelling=true)]
    static extern IntPtr WTSVirtualChannelOpenEx(uint session, string name, uint flags);
    [DllImport("wtsapi32.dll", SetLastError=true)]
    static extern bool WTSVirtualChannelWrite(IntPtr h, byte[] data, int size, out int written);
    [DllImport("wtsapi32.dll", SetLastError=true)]
    static extern bool WTSVirtualChannelRead(IntPtr h, int timeout, [Out] byte[] data, int size, out int read);
    [DllImport("wtsapi32.dll", SetLastError=true)]
    public static extern bool WTSVirtualChannelClose(IntPtr h);

    static Exception Error(string op) {
        int code = Marshal.GetLastWin32Error();
        return new Exception(op + " Win32 " + code + ": " + new Win32Exception(code).Message);
    }
    public static IntPtr Open() {
        IntPtr h = WTSVirtualChannelOpenEx(uint.MaxValue, "ECHO", 1);
        if (h == IntPtr.Zero) throw Error("Open ECHO");
        return h;
    }

    // DVC reads can include CHANNEL_PDU_HEADER (total length, flags) on every chunk.
    class Reply {
        readonly byte[] expected;
        int offset, remaining;
        bool framed;
        public Reply(byte[] data) { expected = data; }
        public bool Accept(byte[] buf, int count) {
            if (offset == 0) framed = count < 4 || BitConverter.ToInt32(buf,0) != Magic;
            int start = 0;
            if (framed) {
                if (count <= 8) throw new Exception("Short PDU: " + count);
                int length = BitConverter.ToInt32(buf,0);
                int flags = BitConverter.ToInt32(buf,4);
                bool first = (flags & 1) != 0, last = (flags & 2) != 0;
                if (first != (remaining == 0)) throw new Exception("Unexpected PDU flags " + flags);
                if (first) remaining = length;
                if (remaining <= 0 || remaining > expected.Length - offset) throw new Exception("Invalid PDU length " + length);
                remaining -= count - 8;
                if (remaining < 0 || last != (remaining == 0)) throw new Exception("PDU boundary mismatch");
                start = 8;
            }
            for (int i=start; i<count; i++,offset++)
                if (offset >= expected.Length || buf[i] != expected[offset])
                    throw new Exception("Echo mismatch at byte " + offset);
            return offset == expected.Length;
        }
    }
    const int Magic = 0x31484345;
    public static double Measure(IntPtr h, int size, int seq, bool mock) {
        byte[] data = new byte[size], buf = new byte[65536+8];
        new Random(seq).NextBytes(data);
        BitConverter.GetBytes(Magic).CopyTo(data,0);
        BitConverter.GetBytes(seq).CopyTo(data,4);
        Reply reply = new Reply(data);
        int n, pos = 0;
        Stopwatch clock = Stopwatch.StartNew();
        if (!mock) {
            if (!WTSVirtualChannelWrite(h,data,size,out n)) throw Error("Write");
            if (n != size) throw new Exception("Partial write: " + n);
        }
        while (true) {
            int left = 10000 - (int)clock.ElapsedMilliseconds;
            if (left <= 0) throw new TimeoutException("ECHO timeout");
            if (mock) {
                int len = Math.Min(1600,size-pos);
                int header = seq % 2 == 0 ? 8 : 0;
                if (header != 0) {
                    BitConverter.GetBytes(size).CopyTo(buf,0);
                    BitConverter.GetBytes((pos==0?1:0) | (pos+len==size?2:0)).CopyTo(buf,4);
                }
                Array.Copy(data,pos,buf,header,len);
                pos += len;
                n = header + len;
            } else if (!WTSVirtualChannelRead(h,left,buf,buf.Length,out n)) throw Error("Read");
            if (n == 0) throw new TimeoutException("Empty ECHO read");
            if (reply.Accept(buf,n)) return clock.Elapsed.TotalMilliseconds;
        }
    }
    public static void CheckMismatch() {
        try { new Reply(BitConverter.GetBytes(Magic)).Accept(new byte[]{69,67,72,49,0},5); }
        catch (Exception e) { if (e.Message.StartsWith("Echo mismatch")) return; throw; }
        throw new Exception("Invalid echo accepted");
    }
}
'@
$handle = [IntPtr]::Zero
$report = [ordered]@{
    utc = [DateTime]::UtcNow.ToString('o')
    self_test = [bool]$SelfTest
    open_ms = $null
    samples = @()
    summary = @()
    error = $null
}
$seq = 0
try {
    if ($SelfTest) {
        [RdpEcho]::CheckMismatch()
    } else {
        Write-Host 'Opening ECHO on current RDP session...'
        $timer = [Diagnostics.Stopwatch]::StartNew()
        $handle = [RdpEcho]::Open()
        $report.open_ms = $timer.Elapsed.TotalMilliseconds
        Write-Host "Open $($report.open_ms) ms"
    }
    foreach ($size in 1024,65536) {
        foreach ($pause in 0,4000) {
            Write-Host "Testing $size bytes, pause $pause ms (warmup + 20)"
            $times = @()
            for ($i=0; $i -le 20; $i++) {
                if ($pause -and $i -and !$SelfTest) { Start-Sleep -Milliseconds $pause }
                $seq++
                $ms = [RdpEcho]::Measure($handle,$size,$seq,[bool]$SelfTest)
                $report.samples += [ordered]@{seq=$seq; bytes=$size; pause_ms=$pause; warmup=($i -eq 0); ms=$ms}
                if ($i) { $times += $ms }
                if ($i -and $i % 5 -eq 0) { Write-Host "$i/20" }
            }
            $sorted = $times | Sort-Object
            $median = [math]::Round($sorted[9],3)
            $p95 = [math]::Round($sorted[18],3)
            $report.summary += [ordered]@{bytes=$size; pause_ms=$pause; median_ms=$median; p95_ms=$p95}
            Write-Host "Median $median ms, p95 $p95 ms"
        }
    }
} catch {
    $report.error = "Sample $seq - $($_.Exception.GetBaseException().Message)"
    Write-Warning $report.error
} finally {
    if ($handle -ne [IntPtr]::Zero) { [void][RdpEcho]::WTSVirtualChannelClose($handle) }
    if (!$SelfTest) {
        $name = 'echo-' + [guid]::NewGuid().ToString('N') + '.json'
        $json = $report | ConvertTo-Json -Depth 5
        try { [IO.File]::WriteAllText("$PSScriptRoot\$name",$json) }
        catch {
            Write-Warning 'Redirected drive unavailable. Saving to terminal TEMP.'
            [IO.File]::WriteAllText("$env:TEMP\$name",$json)
            Write-Host "$env:TEMP\$name"
        }
        Write-Host "Report: $name"
    }
}
if ($report.error) { exit 1 }
if ($SelfTest) { Write-Host 'SELF-TEST ONLY. No RDP measurements.' }
