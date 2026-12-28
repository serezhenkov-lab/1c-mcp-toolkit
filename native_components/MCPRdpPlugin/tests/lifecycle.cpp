// Local mock of mstsc and the pipe endpoint. The DLL verifies the actual
// executable name, SID, Windows session and pinned build hash as usual.
#include "host.h"
#include <wrl/wrappers/corewrappers.h>
#include <array>
#include <atomic>
#include <string>
#include <thread>

namespace {
constexpr BYTE hello[]={'M','C','P','I',2,0,0,0};
using Tag=std::array<BYTE,16>;

struct Endpoint final : RuntimeClass<RuntimeClassFlags<ClassicCom>,IWTSVirtualChannel> {
    Wrappers::Event received{CreateEventW(nullptr,FALSE,FALSE,nullptr)};
    Wrappers::Event closed{CreateEventW(nullptr,TRUE,FALSE,nullptr)};
    std::atomic<BYTE> reply{};
    HRESULT STDMETHODCALLTYPE Write(ULONG n,BYTE* data,IUnknown*) override {
        CHECK(n==1 && WaitForSingleObject(closed.Get(),0)==WAIT_TIMEOUT);
        reply=*data;
        CHECK(SetEvent(received.Get()));
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE Close() override {
        CHECK(SetEvent(closed.Get()));
        return S_OK;
    }
};

struct Probe {
    ComPtr<Endpoint> channel=Make<Endpoint>();
    ComPtr<IWTSVirtualChannelCallback> cb;
    Wrappers::FileHandle peer;
    Tag tag{};

    void read(BYTE* p,DWORD left) {
        while (left) {
            DWORD n=0;
            CHECK(ReadFile(peer.Get(),p,left,&n,nullptr) && n);
            p+=n;
            left-=n;
        }
    }
    void write(const BYTE* p,DWORD size) {
        DWORD n=0;
        CHECK(WriteFile(peer.Get(),p,size,&n,nullptr) && n==size);
    }
    void begin(Session& session) {
        auto name=L"\\\\.\\pipe\\1c-mcp-toolkit-native-"+std::to_wstring(GetCurrentProcessId());
        peer.Attach(CreateNamedPipeW(name.c_str(),PIPE_ACCESS_DUPLEX,PIPE_REJECT_REMOTE_CLIENTS,
                                     PIPE_UNLIMITED_INSTANCES,4096,4096,0,nullptr));
        CHECK(peer.IsValid());
        CHECK(session.open(channel.Get(),cb));
        CHECK(ConnectNamedPipe(peer.Get(),nullptr) || GetLastError()==ERROR_PIPE_CONNECTED);
        DWORD pid=0,available=0;
        CHECK(GetNamedPipeClientProcessId(peer.Get(),&pid) && pid==GetCurrentProcessId());
        BYTE intro[sizeof(hello)];
        read(intro,sizeof(intro));
        CHECK(!memcmp(intro,hello,sizeof(intro)));
        CHECK(PeekNamedPipe(peer.Get(),nullptr,0,nullptr,&available,nullptr) && !available);
    }
    void accept() {
        write(hello,3);
        write(hello+3,sizeof(hello)-3);
        read(tag.data(),DWORD(tag.size()));
    }
    void open(Session& session) {
        begin(session);
        accept();
    }
    void ping(BYTE value) {
        BYTE b=0;
        CHECK(cb->OnDataReceived(1,&value)==S_OK);
        read(&b,1);
        CHECK(b==value);
        b^=0x5a;
        write(&b,1);
        CHECK(WaitForSingleObject(channel->received.Get(),3000)==WAIT_OBJECT_0 && channel->reply==b);
    }
    void eof() {
        BYTE b=0;
        DWORD n=0;
        CHECK(!ReadFile(peer.Get(),&b,1,&n,nullptr) && GetLastError()==ERROR_BROKEN_PIPE && n==0);
    }
    void retired() {
        BYTE b=0;
        CHECK(cb->OnDataReceived(1,&b)==E_ABORT);
        CHECK(WaitForSingleObject(channel->closed.Get(),2000)==WAIT_OBJECT_0);
        eof();
        CHECK(cb->OnClose()==S_OK);
    }
};

void reject(Session& session) {
    Probe probe;
    CHECK(!session.open(probe.channel.Get(),probe.cb));
}

void parallelStreams() {
    Session a,b;
    CHECK(a.plugin->Connected()==S_OK && b.plugin->Connected()==S_OK);
    std::array<Probe,8> streams;
    for (size_t i=0;i<streams.size();++i) {
        streams[i].open(i<5?a:b);
        CHECK(streams[i].tag!=Tag{});
        CHECK(streams[i].tag==streams[i<5?0:5].tag);
    }
    CHECK(streams[0].tag!=streams[5].tag);
    reject(a);
    reject(b);
    std::array<std::thread,8> senders;
    for (size_t i=0;i<senders.size();++i) {
        senders[i]=std::thread([&,i] {
            CHECK(SUCCEEDED(CoInitializeEx(nullptr,COINIT_MULTITHREADED)));
            for (int j=0;j<32;++j) streams[i].ping(BYTE(32*i+j));
            CoUninitialize();
        });
    }
    for (auto& sender:senders) sender.join();
    puts("PASS 8 concurrent streams across two plugin instances, ninth rejected");

    CHECK(a.plugin->Disconnected(0)==S_OK);
    reject(a);
    CHECK(a.plugin->Connected()==S_OK);
    for (int i=0;i<5;++i) streams[i].retired();
    Probe fresh;
    fresh.open(a);
    CHECK(fresh.tag!=Tag{} && fresh.tag!=streams[0].tag && fresh.tag!=streams[5].tag);
    fresh.ping(42);
    CHECK(a.plugin->Terminated()==S_OK);
    reject(a);
    fresh.retired();
    for (int i=5;i<8;++i) streams[i].ping(BYTE(i));
    CHECK(b.plugin->Terminated()==S_OK);
    for (int i=5;i<8;++i) streams[i].retired();
    puts("PASS permanent retirement of old callbacks and independent reconnect");
}

void lifecycle() {
    Session session;
    Probe early,form,bad,full,pending,fresh;
    early.begin(session);
    CHECK(session.plugin->Connected()==S_OK);
    early.accept();
    CHECK(early.tag==Tag{});
    early.ping(7);
    form.open(session);
    CHECK(form.tag!=Tag{});

    BYTE b=42;
    bad.begin(session);
    CHECK(bad.cb->OnDataReceived(1,&b)==S_OK);
    const BYTE wrong[]={'M','C','P','I',1,0,0,0};
    bad.write(wrong,sizeof(wrong));
    CHECK(WaitForSingleObject(bad.channel->closed.Get(),3000)==WAIT_OBJECT_0);
    bad.retired();
    form.ping(8);

    full.begin(session);
    BYTE chunk[4096]{};
    for (int i=0;i<64;++i) CHECK(full.cb->OnDataReceived(sizeof(chunk),chunk)==S_OK);
    CHECK(full.cb->OnDataReceived(1,&b)==E_ABORT);
    full.accept();
    full.retired();
    form.ping(9);
    puts("PASS zero tag before Connected, bad version and queue overflow isolated");

    pending.begin(session);
    CHECK(pending.cb->OnDataReceived(1,&b)==S_OK);
    CHECK(session.plugin->Disconnected(0)==S_OK);
    CHECK(session.plugin->Connected()==S_OK);
    pending.retired();
    early.retired();
    form.retired();
    fresh.open(session);
    CHECK(fresh.tag!=Tag{} && fresh.tag!=form.tag);
    fresh.ping(10);
    CHECK(fresh.cb->OnDataReceived(1,&b)==S_OK);
    CHECK(fresh.cb->OnClose()==S_OK);
    BYTE last=0;
    fresh.read(&last,1);
    CHECK(last==b);
    fresh.eof();
    CHECK(session.plugin->Terminated()==S_OK);
    puts("PASS cancellation during MCPI handshake and graceful final data delivery");
}
}

int main() {
    // Bound the entire test, including synchronous mock pipe calls.
    std::thread([] { Sleep(30000); fprintf(stderr,"native test timed out\n"); ExitProcess(1); }).detach();
    CHECK(SUCCEEDED(CoInitializeEx(nullptr,COINIT_MULTITHREADED)));
    parallelStreams();
    lifecycle();
    CoUninitialize();
    return 0;
}
