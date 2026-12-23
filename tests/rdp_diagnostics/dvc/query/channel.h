#pragma once
#include <windows.h>
#include <tsvirtualchannels.h>
#include <wrl.h>
#include <atomic>
#include <cstring>
#include "pair.h"
namespace bench {
using namespace Microsoft::WRL;
constexpr char name[]="MCPQ61";
}
using namespace bench;

// The plugin can only reach the random local pipe of this build. No HTTP listener.
// Never block an mstsc callback waiting for the SDK or a response from 1C.
class Channel final : public RuntimeClass<RuntimeClassFlags<ClassicCom>,IWTSVirtualChannelCallback> {
    ComPtr<IWTSVirtualChannel> channel;
    HANDLE pipe=INVALID_HANDLE_VALUE;
    HANDLE arrived=CreateEventW(nullptr,FALSE,FALSE,nullptr);
    std::atomic<bool> started{false}, closed{false};
    SRWLOCK lock=SRWLOCK_INIT;
    BYTE response[1500]{};
    DWORD length=0;
    HMODULE module=nullptr;

    static DWORD WINAPI pump(void* arg) {
        auto self=static_cast<Channel*>(arg);
        auto dll=self->module;
        HRESULT init=CoInitializeEx(nullptr,COINIT_MULTITHREADED);
        if(SUCCEEDED(init)) {
            self->relay();
            CoUninitialize();
        }
        self->closed=true;
        self->Release();
        FreeLibraryAndExitThread(dll,0);
    }

    void relay() {
        AcquireSRWLockShared(&lock);
        auto target=channel;
        ReleaseSRWLockShared(&lock);
        if(!target) return;
        pipe=CreateFileW(testPipe,GENERIC_READ|GENERIC_WRITE,0,nullptr,OPEN_EXISTING,
                         SECURITY_SQOS_PRESENT|SECURITY_IDENTIFICATION,nullptr);
        if(pipe==INVALID_HANDLE_VALUE) return;
        DWORD mode=PIPE_READMODE_MESSAGE,n=0;
        if(!SetNamedPipeHandleState(pipe,&mode,nullptr,nullptr) ||
           !WriteFile(pipe,hello61,sizeof(hello61)-1,&n,nullptr)) return;
        for(int i=0;i<41 && !closed;++i) {
            BYTE buf[1500];
            if(!ReadFile(pipe,buf,sizeof(buf),&n,nullptr) || !n || closed) break;
            if(FAILED(target->Write(n,buf,nullptr))) break;
            // OnClose can race the event. Drain an already buffered reply first.
            if(WaitForSingleObject(arrived,30000)!=WAIT_OBJECT_0) break;
            AcquireSRWLockExclusive(&lock);
            DWORD len=length;
            memcpy(buf,response,len);
            length=0;
            ReleaseSRWLockExclusive(&lock);
            if(!len || !WriteFile(pipe,buf,len,&n,nullptr) || len!=n) break;
            if(i==40 && !closed) {
                // This acknowledges forwarding to the pipe, not SDK processing.
                BYTE receipt[]="forwarded:41";
                target->Write(sizeof(receipt)-1,receipt,nullptr);
            }
        }
    }
public:
    explicit Channel(IWTSVirtualChannel* c) : channel(c) {}
    ~Channel() {
        if(arrived) CloseHandle(arrived);
        if(pipe!=INVALID_HANDLE_VALUE) CloseHandle(pipe);
    }
    HRESULT STDMETHODCALLTYPE OnDataReceived(ULONG n,BYTE* data) override {
        if(!data || !n || n>sizeof(response) || !arrived || closed) return E_INVALIDARG;
        if(!started.exchange(true)) {
            if(n!=sizeof(hello61)-1 || memcmp(data,hello61,n)) { closed=true; return E_ACCESSDENIED; }
            if(!GetModuleHandleExW(GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS,
                                   reinterpret_cast<LPCWSTR>(&pump),&module)) return E_FAIL;
            AddRef();
            HANDLE thread=CreateThread(nullptr,0,pump,this,0,nullptr);
            if(!thread) { FreeLibrary(module); Release(); return E_FAIL; }
            CloseHandle(thread);
            return S_OK;
        }
        AcquireSRWLockExclusive(&lock);
        bool ok=length==0;
        if(ok) { memcpy(response,data,n); length=n; }
        ReleaseSRWLockExclusive(&lock);
        if(ok) SetEvent(arrived);
        return ok ? S_OK : E_UNEXPECTED;
    }
    HRESULT STDMETHODCALLTYPE OnClose() override {
        closed=true;
        ComPtr<IWTSVirtualChannel> old;
        AcquireSRWLockExclusive(&lock);
        old.Swap(channel);
        ReleaseSRWLockExclusive(&lock);
        if(arrived) SetEvent(arrived);
        return S_OK;
    }
};
