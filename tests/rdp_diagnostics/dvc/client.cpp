#ifdef MCP_QUERY_STAND
#include "query/channel.h"
#else
#include "protocol.h"
using namespace bench;

class Channel final : public RuntimeClass<RuntimeClassFlags<ClassicCom>,IWTSVirtualChannelCallback> {
    ComPtr<IWTSVirtualChannel> channel;
    SRWLOCK lock = SRWLOCK_INIT;
public:
    explicit Channel(IWTSVirtualChannel* c) : channel(c) {}
    HRESULT STDMETHODCALLTYPE OnDataReceived(ULONG n, BYTE* data) override {
        AcquireSRWLockShared(&lock);
        auto target=channel;
        ReleaseSRWLockShared(&lock);
        if (!target) return E_ABORT;
        try {
            auto h=verify(data,n,false);
            h.flags |= Reply;
            auto packet=encode(h,payload(h));
            return target->Write(ULONG(packet.size()),packet.data(),nullptr);
        } catch (...) { return E_INVALIDARG; }
    }
    HRESULT STDMETHODCALLTYPE OnClose() override {
        ComPtr<IWTSVirtualChannel> old;
        AcquireSRWLockExclusive(&lock);
        old.Swap(channel);
        ReleaseSRWLockExclusive(&lock);
        return S_OK;
    }
};

#endif

class Listener final : public RuntimeClass<RuntimeClassFlags<ClassicCom>,IWTSListenerCallback> {
public:
    HRESULT STDMETHODCALLTYPE OnNewChannelConnection(IWTSVirtualChannel* c,BSTR,BOOL* accept,
                                                       IWTSVirtualChannelCallback** out) override {
        if (!accept || !out || !c) return E_POINTER;
        *out=Make<Channel>(c).Detach();
        *accept=(*out!=nullptr);
        return *accept ? S_OK : E_OUTOFMEMORY;
    }
};

class Plugin final : public RuntimeClass<RuntimeClassFlags<ClassicCom>,IWTSPlugin> {
    ComPtr<IWTSListener> listener;
    ComPtr<Listener> callback;
public:
    HRESULT STDMETHODCALLTYPE Initialize(IWTSVirtualChannelManager* manager) override {
        if (!manager) return E_POINTER;
        callback=Make<Listener>();
        if (!callback) return E_OUTOFMEMORY;
        return manager->CreateListener(bench::name,0,callback.Get(),listener.ReleaseAndGetAddressOf());
    }
    HRESULT STDMETHODCALLTYPE Connected() override { return S_OK; }
    HRESULT STDMETHODCALLTYPE Disconnected(DWORD) override { return S_OK; }
    HRESULT STDMETHODCALLTYPE Terminated() override {
        listener.Reset();
        callback.Reset();
        return S_OK;
    }
};

extern "C" __declspec(dllexport) HRESULT WINAPI VirtualChannelGetInstance(
    REFIID iid, ULONG* count, void** objects) {
    if (!count) return E_POINTER;
    if (iid!=__uuidof(IWTSPlugin)) return E_NOINTERFACE;
    if (!objects) { *count=1; return S_OK; }
    if (!*count) return E_INVALIDARG;
    *count=1;
    objects[0]=static_cast<IWTSPlugin*>(Make<Plugin>().Detach());
    return objects[0] ? S_OK : E_OUTOFMEMORY;
}
