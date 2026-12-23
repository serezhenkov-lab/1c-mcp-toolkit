#pragma once
#include <wtsapi32.h>
#include <chrono>
#include <psapi.h>
#pragma comment(lib,"psapi.lib")
#pragma comment(lib,"wtsapi32.lib")
#include "pair.h"

namespace dvc61 {
inline nlohmann::json sample() {
    FILETIME created{},exit{},kernel{},user{};
    PROCESS_MEMORY_COUNTERS_EX mem{};
    auto proc=GetCurrentProcess();
    if(!GetProcessTimes(proc,&created,&exit,&kernel,&user) ||
       !GetProcessMemoryInfo(proc,reinterpret_cast<PROCESS_MEMORY_COUNTERS*>(&mem),sizeof(mem)))
        throw std::runtime_error("Process metrics unavailable");
    auto ticks=[](FILETIME t) { return (UINT64(t.dwHighDateTime)<<32)|t.dwLowDateTime; };
    return {{"pid",GetCurrentProcessId()},{"created",ticks(created)},{"ms",GetTickCount64()},
            {"cpu",ticks(kernel)+ticks(user)},{"private",mem.PrivateUsage},{"rss",mem.WorkingSetSize}};
}
// Test-only marker in the fresh terminal directory. Never write to the
// redirected drive from the measured request path.
inline void recordReceipt(const std::string& id) {
    wchar_t path[MAX_PATH];
    DWORD len=GetEnvironmentVariableW(L"MCPQ61_RECEIPT",path,MAX_PATH);
    if(!len || len>=MAX_PATH) return;
    HANDLE f=CreateFileW(path,GENERIC_WRITE,0,nullptr,CREATE_NEW,FILE_ATTRIBUTE_NORMAL,nullptr);
    if(f==INVALID_HANDLE_VALUE) return;
    DWORD written=0;
    WriteFile(f,id.data(),DWORD(id.size()),&written,nullptr);
    CloseHandle(f);
}

struct Endpoint {
    bool local;
    HANDLE h;
    explicit Endpoint(bool test) : local(test), h(nullptr) {
        if (local) {
            h=CreateFileW(testPipe,GENERIC_READ|GENERIC_WRITE,0,nullptr,OPEN_EXISTING,
                          SECURITY_SQOS_PRESENT|SECURITY_IDENTIFICATION,nullptr);
            if(h==INVALID_HANDLE_VALUE) h=nullptr;
            DWORD mode=PIPE_READMODE_MESSAGE;
            if(h && !SetNamedPipeHandleState(h,&mode,nullptr,nullptr)) { CloseHandle(h); h=nullptr; }
        } else {
            char channel[]="MCPQ61";
            h=WTSVirtualChannelOpenEx(WTS_CURRENT_SESSION,channel,WTS_CHANNEL_OPTION_DYNAMIC);
        }
    }
    ~Endpoint() { close(); }
    void close() {
        if(h && local) CloseHandle(h);
        if(h && !local) WTSVirtualChannelClose(h);
        h=nullptr;
    }
    bool send(std::string text) {
        DWORD n=0;
        if(text.size()>1500) return false;
        auto size=DWORD(text.size());
        return (local ? WriteFile(h,text.data(),size,&n,nullptr)
                      : WTSVirtualChannelWrite(h,text.data(),size,&n)) && n==size;
    }
    int idle=0;
    DWORD lastError=0;
    bool read(std::string& text,bool soak=false) {
        char buf[2048];
        DWORD n=0;
        if(local) {
            DWORD avail=0;
            if(!PeekNamedPipe(h,nullptr,0,nullptr,&avail,nullptr)) { lastError=GetLastError(); return false; }
            if(!avail) { Sleep(1); return true; }
            if(!ReadFile(h,buf,sizeof(buf),&n,nullptr) || !n) return false;
            text.assign(buf,n);
        } else {
            // Allow cold SDK initialization and the deliberate four-second gaps.
            if(!WTSVirtualChannelRead(h,15000,buf,sizeof(buf),&n)) {
                DWORD err=GetLastError();
                if(soak && err==ERROR_IO_INCOMPLETE) { ++idle; Sleep(10); return true; }
                lastError=err;
                if(!soak) send("read-error-"+std::to_string(err));
                return false;
            }
            if(!n) return true;
            DWORD len, flags;
            if(n<=8) { send("short-frame"); return false; }
            memcpy(&len,buf,4);
            memcpy(&flags,buf+4,4);
            if(len!=n-8 || (flags&3)!=3 || len>1500) { send("bad-frame"); return false; }
            text.assign(buf+8,len);
        }
        return true;
    }
};
}
