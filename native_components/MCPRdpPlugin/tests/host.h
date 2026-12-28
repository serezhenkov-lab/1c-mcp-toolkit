#pragma once
#include <windows.h>
#include <tsvirtualchannels.h>
#include <wrl.h>
#include <cstdio>

using namespace Microsoft::WRL;

#define CHECK(x) do { if (!(x)) { \
    fprintf(stderr,"host failure %s:%d: %s\n",__FILE__,__LINE__,#x); ExitProcess(1); \
} } while (0)

struct Host final : RuntimeClass<RuntimeClassFlags<ClassicCom>,IWTSVirtualChannelManager,IWTSListener> {
    ComPtr<IWTSListenerCallback> listener;
    HRESULT STDMETHODCALLTYPE GetConfiguration(IPropertyBag**) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE CreateListener(const char* name,ULONG,IWTSListenerCallback* cb,IWTSListener** out) override {
#ifdef TOOLKIT_DEV
        if (strcmp(name,"MCPDEV1")) return E_INVALIDARG;
#else
        if (strcmp(name,"MCPDVC1")) return E_INVALIDARG;
#endif
        listener=cb;
        *out=this;
        AddRef();
        return S_OK;
    }
};

struct Session {
    ComPtr<Host> host=Make<Host>();
    ComPtr<IWTSPlugin> plugin;
    Session() {
        static HMODULE dll=LoadLibraryW(L".\\MCPRdpPlugin.dll");
        CHECK(dll);
        using Entry=HRESULT(WINAPI*)(REFIID,ULONG*,void**);
        auto entry=reinterpret_cast<Entry>(GetProcAddress(dll,"VirtualChannelGetInstance"));
        void* obj=nullptr;
        ULONG count=1;
        CHECK(entry && entry(__uuidof(IWTSPlugin),&count,&obj)==S_OK);
        plugin.Attach(static_cast<IWTSPlugin*>(obj));
        CHECK(plugin->Initialize(host.Get())==S_OK);
    }
    bool open(IWTSVirtualChannel* channel,ComPtr<IWTSVirtualChannelCallback>& cb) {
        BOOL accepted=FALSE;
        CHECK(host->listener->OnNewChannelConnection(channel,nullptr,&accepted,&cb)==S_OK);
        CHECK((accepted!=FALSE)==(cb.Get()!=nullptr));
        return accepted!=FALSE;
    }
};
