// Runs the real DLL in a local mock of mstsc. stdin -> OnDataReceived,
// IWTSVirtualChannel::Write -> stdout. No registry, server, or 1C required.
#include "host.h"

struct StdoutChannel final : RuntimeClass<RuntimeClassFlags<ClassicCom>,IWTSVirtualChannel> {
    HRESULT STDMETHODCALLTYPE Write(ULONG n,BYTE* data,IUnknown*) override {
        DWORD sent=0;
        return WriteFile(GetStdHandle(STD_OUTPUT_HANDLE),data,n,&sent,nullptr) && sent==n ? S_OK : E_FAIL;
    }
    HRESULT STDMETHODCALLTYPE Close() override {
        CloseHandle(GetStdHandle(STD_OUTPUT_HANDLE));
        return S_OK;
    }
};

int main() {
    CHECK(SUCCEEDED(CoInitializeEx(nullptr,COINIT_MULTITHREADED)));
    Session session;
    CHECK(session.plugin->Connected()==S_OK);
    auto channel=Make<StdoutChannel>();
    ComPtr<IWTSVirtualChannelCallback> cb;
    CHECK(session.open(channel.Get(),cb));
    BYTE buf[1500];
    DWORD n=0;
    while (ReadFile(GetStdHandle(STD_INPUT_HANDLE),buf,sizeof(buf),&n,nullptr) && n) {
        CHECK(SUCCEEDED(cb->OnDataReceived(n,buf)));
    }
    cb->OnClose();
    cb.Reset();
    // Allow the worker to forward buffered data before the mock exits.
    Sleep(200);
    CHECK(session.plugin->Terminated()==S_OK);
    return 0;
}
