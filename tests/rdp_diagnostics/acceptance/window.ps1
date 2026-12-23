# Local samples only. WM_NULL never changes the contents of the form.
Add-Type -TypeDefinition @'
using System;
using System.IO;
using System.Threading;
using System.Diagnostics;
using System.Runtime.InteropServices;
using System.Globalization;
public class Window68 {
 [DllImport("user32.dll")] static extern IntPtr SendMessageTimeout(IntPtr w,uint m,UIntPtr a,IntPtr b,uint f,uint timeout,out UIntPtr result);
 [DllImport("user32.dll")] static extern bool IsWindowVisible(IntPtr w);
 [DllImport("user32.dll")] static extern bool IsIconic(IntPtr w);
 [DllImport("user32.dll")] static extern uint GetWindowThreadProcessId(IntPtr w,out uint id);
 [DllImport("kernel32.dll")] static extern bool GetProcessIoCounters(IntPtr process,out Counters io);
 [StructLayout(LayoutKind.Sequential)] struct Counters { public ulong read,write,other,rbytes,wbytes,obytes; }
 volatile bool stop;
 Thread worker;
 public string error;
 public void Start(int id,string path) {
  worker=new Thread(delegate(){
   try {
    using(var p=Process.GetProcessById(id))
    using(var log=new StreamWriter(path,false,System.Text.Encoding.ASCII)){
     log.AutoFlush=true;
     log.WriteLine("utc,cpu,private,handles,read,write,other,visible,ok,ms");
     while(!stop && !p.HasExited) {
      p.Refresh();
      IntPtr w=p.MainWindowHandle;
      uint owner;
      bool visible=w!=IntPtr.Zero && IsWindowVisible(w) && !IsIconic(w) && GetWindowThreadProcessId(w,out owner)!=0 && owner==id;
      Counters io;
      if(!GetProcessIoCounters(p.Handle,out io)) throw new IOException("IO counters");
      string prefix=String.Format(CultureInfo.InvariantCulture,"{0:O},{1:F1},{2},{3},{4},{5},{6},{7}",DateTime.UtcNow,p.TotalProcessorTime.TotalMilliseconds,p.PrivateMemorySize64,p.HandleCount,io.read,io.write,io.other,visible?1:0);
      UIntPtr result;
      var timer=Stopwatch.StartNew();
      bool ok=visible && SendMessageTimeout(w,0,UIntPtr.Zero,IntPtr.Zero,3,2000,out result)!=IntPtr.Zero;
      double ms=timer.Elapsed.TotalMilliseconds;
      log.WriteLine(String.Format(CultureInfo.InvariantCulture,"{0},{1},{2:F3}",prefix,ok?1:0,ms));
      Thread.Sleep(250);
     }
    }
   } catch(Exception e) {error=e.Message;}
  });
  worker.IsBackground=true;
  worker.Start();
 }
 public void Finish(){stop=true;if(!worker.Join(4000))throw new TimeoutException();}
}
'@
$window68=New-Object Window68
