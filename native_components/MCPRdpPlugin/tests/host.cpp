// Runs the real DLL in a local mock of mstsc. stdin -> OnDataReceived,
// IWTSVirtualChannel::Write -> stdout. No registry, server, or 1C required.
#include <windows.h>
#include <tsvirtualchannels.h>
#include <wrl.h>
#include <cstdio>

using namespace Microsoft::WRL;

struct Host final : RuntimeClass<RuntimeClassFlags<ClassicCom>,
                                IWTSVirtualChannelManager,IWTSListener,IWTSVirtualChannel> {
    ComPtr<IWTSListenerCallback> listener;
    HRESULT STDMETHODCALLTYPE GetConfiguration(IPropertyBag**) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE CreateListener(const char* name,ULONG,IWTSListenerCallback* cb,IWTSListener** out) override {
        if (strcmp(name,"MCPDVC1")) return E_INVALIDARG;
        listener=cb;
        *out=this;
        AddRef();
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE Write(ULONG n,BYTE* data,IUnknown*) override {
        DWORD sent=0;
        return WriteFile(GetStdHandle(STD_OUTPUT_HANDLE),data,n,&sent,nullptr) && sent==n ? S_OK : E_FAIL;
    }
    HRESULT STDMETHODCALLTYPE Close() override {
        CloseHandle(GetStdHandle(STD_OUTPUT_HANDLE));
        return S_OK;
    }
};

#define CHECK(x) if(!(x)) { fprintf(stderr,"host failure line %d\n",__LINE__);return 1; }
int main() {
    CHECK(SUCCEEDED(CoInitializeEx(nullptr,COINIT_MULTITHREADED)));
    auto host=Make<Host>();
    HMODULE dll=LoadLibraryW(L".\\MCPRdpPlugin.dll");
    CHECK(dll);
    using Entry=HRESULT(WINAPI*)(REFIID,ULONG*,void**);
    auto entry=reinterpret_cast<Entry>(GetProcAddress(dll,"VirtualChannelGetInstance"));
    void* obj=nullptr;
    ULONG count=1;
    CHECK(entry && entry(__uuidof(IWTSPlugin),&count,&obj)==S_OK);
    ComPtr<IWTSPlugin> plugin;
    plugin.Attach(static_cast<IWTSPlugin*>(obj));
    CHECK(plugin->Initialize(host.Get())==S_OK && plugin->Connected()==S_OK);
    BOOL accepted=FALSE;
    ComPtr<IWTSVirtualChannelCallback> cb;
    CHECK(host->listener->OnNewChannelConnection(host.Get(),nullptr,&accepted,&cb)==S_OK && accepted);
    BYTE buf[1500];
    DWORD n=0;
    while (ReadFile(GetStdHandle(STD_INPUT_HANDLE),buf,sizeof(buf),&n,nullptr) && n) {
        CHECK(SUCCEEDED(cb->OnDataReceived(n,buf)));
    }
    cb->OnClose();
    cb.Reset();
    // Allow the worker to forward buffered data before the mock exits.
    Sleep(200);
    plugin->Terminated();
    return 0;
}
