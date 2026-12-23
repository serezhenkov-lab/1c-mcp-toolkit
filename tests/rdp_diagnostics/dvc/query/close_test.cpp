// Real plugin and message pipe, simulated mstsc callbacks. One case per process.
#include <windows.h>
#include <tsvirtualchannels.h>
#include <wrl.h>
#include <atomic>
#include <cstdio>
#include <string>
#include "pair.h"
using namespace Microsoft::WRL;

struct TestChannel final : RuntimeClass<RuntimeClassFlags<ClassicCom>,
                                       IWTSVirtualChannelManager,IWTSListener,IWTSVirtualChannel> {
    ComPtr<IWTSListenerCallback> listener;
    ComPtr<IWTSVirtualChannelCallback> callback;
    std::string mode;
    std::atomic<int> requests{0}, receipts{0};
    HANDLE done=CreateEventW(nullptr,TRUE,FALSE,nullptr);
    ~TestChannel() { CloseHandle(done); }
    HRESULT STDMETHODCALLTYPE GetConfiguration(IPropertyBag**) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE CreateListener(const char* name,ULONG,IWTSListenerCallback* cb,IWTSListener** out) override {
        if(strcmp(name,"MCPQ61")) return E_INVALIDARG;
        listener=cb;
        *out=this;
        AddRef();
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE Write(ULONG n,BYTE* data,IUnknown*) override {
        std::string msg(reinterpret_cast<char*>(data),n);
        if(msg=="forwarded:41") {
            ++receipts;
            SetEvent(done);
            return S_OK;
        }
        int i=++requests;
        if(msg!=std::to_string(i)) return E_FAIL;
        if(i==41 && mode=="before") {
            callback->OnClose();
            SetEvent(done);
            return S_OK;
        }
        HRESULT hr=callback->OnDataReceived(n,data);
        if(i==41 && mode=="buffered") {
            // Same thread as relay(): OnClose must precede its next wait.
            callback->OnClose();
            SetEvent(done);
        }
        return hr;
    }
    HRESULT STDMETHODCALLTYPE Close() override { return S_OK; }
};

#define REQUIRE(x) do { if(!(x)) { fprintf(stderr,"FAIL line %d\n",__LINE__); return 1; } } while(0)
int main(int argc,char** argv) {
    REQUIRE(argc==2);
    auto mock=Make<TestChannel>();
    mock->mode=argv[1];
    bool normal=mock->mode=="normal";
    REQUIRE(normal || mock->mode=="buffered" || mock->mode=="before");
    HANDLE pipe=CreateNamedPipeW(testPipe,PIPE_ACCESS_DUPLEX|FILE_FLAG_FIRST_PIPE_INSTANCE,
        PIPE_TYPE_MESSAGE|PIPE_READMODE_MESSAGE|PIPE_REJECT_REMOTE_CLIENTS,1,4096,4096,0,nullptr);
    REQUIRE(pipe!=INVALID_HANDLE_VALUE);
    HMODULE dll=LoadLibraryW(L".\\McpQ61.dll");
    REQUIRE(dll);
    using Entry=HRESULT(WINAPI*)(REFIID,ULONG*,void**);
    auto entry=reinterpret_cast<Entry>(GetProcAddress(dll,"VirtualChannelGetInstance"));
    void* obj=nullptr;
    ULONG count=1;
    REQUIRE(entry && entry(__uuidof(IWTSPlugin),&count,&obj)==S_OK);
    ComPtr<IWTSPlugin> plugin;
    plugin.Attach(static_cast<IWTSPlugin*>(obj));
    BOOL accepted=FALSE;
    REQUIRE(plugin->Initialize(mock.Get())==S_OK && plugin->Connected()==S_OK);
    REQUIRE(mock->listener->OnNewChannelConnection(mock.Get(),nullptr,&accepted,&mock->callback)==S_OK && accepted);
    BYTE hello[sizeof(hello61)];
    memcpy(hello,hello61,sizeof(hello));
    REQUIRE(mock->callback->OnDataReceived(sizeof(hello)-1,hello)==S_OK);
    REQUIRE(ConnectNamedPipe(pipe,nullptr) || GetLastError()==ERROR_PIPE_CONNECTED);
    char buf[1500];
    DWORD n=0;
    REQUIRE(ReadFile(pipe,buf,sizeof(buf),&n,nullptr) && std::string(buf,n)==hello61);
    for(int i=1;i<=41;++i) {
        std::string msg=std::to_string(i);
        REQUIRE(WriteFile(pipe,msg.data(),DWORD(msg.size()),&n,nullptr) && n==msg.size());
        if(i==41 && mock->mode=="before") break;
        if(i==41) {
            DWORD available=0;
            auto start=GetTickCount64();
            do {
                REQUIRE(PeekNamedPipe(pipe,nullptr,0,nullptr,&available,nullptr));
                if(!available) Sleep(1);
            } while(!available && GetTickCount64()-start<3000);
            if(!available) { fprintf(stderr,"Missing response 41\n"); return 1; }
        }
        REQUIRE(ReadFile(pipe,buf,sizeof(buf),&n,nullptr) && std::string(buf,n)==msg);
    }
    REQUIRE(WaitForSingleObject(mock->done,3000)==WAIT_OBJECT_0);
    if(normal) mock->callback->OnClose();
    mock->callback.Reset();
    // Closing the final callback reference closes the client end of the pipe.
    REQUIRE(!ReadFile(pipe,buf,sizeof(buf),&n,nullptr) && GetLastError()==ERROR_BROKEN_PIPE);
    REQUIRE(mock->requests==41 && mock->receipts==(normal?1:0));
    plugin->Disconnected(0);
    plugin->Terminated();
    mock->listener.Reset();
    CloseHandle(pipe);
    printf("PASS %s, requests=%d receipts=%d\n",argv[1],mock->requests.load(),mock->receipts.load());
    return 0;
}
