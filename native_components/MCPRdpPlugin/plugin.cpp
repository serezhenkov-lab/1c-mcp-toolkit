// mstsc x64 DVC plug-in. No file transport, sockets or 1C command parser.
#define WIN32_LEAN_AND_MEAN
#define NOMINMAX
#include <windows.h>
#include <wrl.h>
#include <wrl/wrappers/corewrappers.h>
#include <tsvirtualchannels.h>
#include <sddl.h>
#include <bcrypt.h>
#include <algorithm>
#include <array>
#include <atomic>
#include <memory>
#include <string>
#include <vector>
#include "proxy_hash.h"
#ifdef DVC_TEST_LOG
#include <cstdio>
#define TRACE_FAILURE() fprintf(stderr,"DVC failure at %d, Windows %lu\n",__LINE__,GetLastError())
#else
#define TRACE_FAILURE() ((void)0)
#endif
static_assert(sizeof(proxyHash)==65, "Missing proxy SHA-256");

using namespace Microsoft::WRL;

namespace {
struct Handle {
    HANDLE value;
    explicit Handle(HANDLE h = nullptr) : value(h) {}
    ~Handle() { if (valid()) CloseHandle(value); }
    bool valid() const { return value && value != INVALID_HANDLE_VALUE; }
    Handle(const Handle&) = delete;
    Handle& operator=(const Handle&) = delete;
};

struct Identity {
    std::wstring logon, user;
    static std::wstring sid(PSID value) {
        LPWSTR p=nullptr;
        if (!ConvertSidToStringSidW(value, &p)) return {};
        std::unique_ptr<void, decltype(&LocalFree)> memory(p,LocalFree);
        return p;
    }
    bool read(HANDLE process) {
        Handle token;
        if (!OpenProcessToken(process,TOKEN_QUERY,&token.value)) return false;
        DWORD n=0;
        GetTokenInformation(token.value,TokenGroups,nullptr,0,&n);
        if (!n) return false;
        std::vector<BYTE> buf(n);
        if (!GetTokenInformation(token.value,TokenGroups,buf.data(),n,&n)) return false;
        auto groups=reinterpret_cast<TOKEN_GROUPS*>(buf.data());
        for (DWORD i=0; i<groups->GroupCount; ++i) {
            const auto& g=groups->Groups[i];
            if ((g.Attributes & SE_GROUP_LOGON_ID)==SE_GROUP_LOGON_ID) logon=sid(g.Sid);
        }
        GetTokenInformation(token.value,TokenUser,nullptr,0,&n);
        buf.resize(n);
        if (!GetTokenInformation(token.value,TokenUser,buf.data(),n,&n)) return false;
        user=sid(reinterpret_cast<TOKEN_USER*>(buf.data())->User.Sid);
        return !logon.empty() && !user.empty();
    }
};

// The build pairs this DLL with one proxy executable. Rebuild the pair on
// upgrade. No certificate installation or operator interaction is involved.
bool matchesBuild(const wchar_t* path) {
    Handle f(CreateFileW(path,GENERIC_READ,FILE_SHARE_READ,nullptr,OPEN_EXISTING,
                         FILE_FLAG_SEQUENTIAL_SCAN,nullptr));
    if (!f.valid()) return false;
    BCRYPT_ALG_HANDLE alg=nullptr;
    if (BCryptOpenAlgorithmProvider(&alg,BCRYPT_SHA256_ALGORITHM,nullptr,0)<0) return false;
    BCRYPT_HASH_HANDLE hash=nullptr;
    bool ok=BCryptCreateHash(alg,&hash,nullptr,0,nullptr,0,0)>=0;
    BYTE buf[32768], digest[32]{};
    while (ok) {
        DWORD n=0;
        if (!ReadFile(f.value,buf,sizeof(buf),&n,nullptr)) { ok=false; break; }
        if (!n) break;
        ok=BCryptHashData(hash,buf,n,0)>=0;
    }
    ok=ok && BCryptFinishHash(hash,digest,sizeof(digest),0)>=0;
    if (hash) BCryptDestroyHash(hash);
    BCryptCloseAlgorithmProvider(alg,0);
    if (!ok) return false;
    constexpr char hex[]="0123456789ABCDEF";
    for (size_t i=0; i<sizeof(digest); ++i)
        if (hex[digest[i]>>4]!=proxyHash[2*i] || hex[digest[i]&15]!=proxyHash[2*i+1]) return false;
    return true;
}

bool trusted(HANDLE pipe, const Identity& self) {
    DWORD pid=0,local=0,remote=0;
    if (!GetNamedPipeServerProcessId(pipe,&pid) ||
        !ProcessIdToSessionId(pid,&remote) ||
        !ProcessIdToSessionId(GetCurrentProcessId(),&local) || local!=remote) return false;
    Handle peer(OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION,FALSE,pid));
    Identity other;
    if (!peer.valid() || !other.read(peer.value) || other.logon!=self.logon || other.user!=self.user)
        return false;
    wchar_t path[32768];
    DWORD size=ARRAYSIZE(path);
    if (!QueryFullProcessImageNameW(peer.value,0,path,&size)) return false;
    const auto base=wcsrchr(path,L'\\');
    return base && !_wcsicmp(base+1,L"toolkit-proxy.exe") && matchesBuild(path);
}

struct Pending {
    Handle event{CreateEventW(nullptr,TRUE,FALSE,nullptr)};
    OVERLAPPED ov{};
    HANDLE pipe,stop;
    bool active=false;
    Pending(HANDLE h,HANDLE cancel) : pipe(h),stop(cancel) { ov.hEvent=event.value; }
    ~Pending() {
        if (active) {
            CancelIoEx(pipe,&ov);
            DWORD n;
            GetOverlappedResult(pipe,&ov,&n,TRUE);
        }
    }
    bool begin(bool write,BYTE* data,DWORD n) {
        if (!event.valid() || active || WaitForSingleObject(stop,0)!=WAIT_TIMEOUT) return false;
        ResetEvent(event.value);
        BOOL ok=write ? WriteFile(pipe,data,n,nullptr,&ov) : ReadFile(pipe,data,n,nullptr,&ov);
        if (!ok && GetLastError()!=ERROR_IO_PENDING) return false;
        active=true;
        return true;
    }
    bool finish(DWORD& n,DWORD timeout) {
        HANDLE events[]={stop,event.value};
        if (!active || WaitForMultipleObjects(ARRAYSIZE(events),events,FALSE,timeout)!=WAIT_OBJECT_0+1)
            return false;
        active=false;
        return GetOverlappedResult(pipe,&ov,&n,FALSE) && n>0;
    }
    bool transfer(bool write,BYTE* p,DWORD left,DWORD timeout) {
        const auto end=GetTickCount64()+timeout;
        while (left) {
            DWORD n=0;
            const auto now=GetTickCount64();
            if (now>=end || !begin(write,p,left) || !finish(n,DWORD(end-now))) return false;
            p+=n;
            left-=n;
        }
        return true;
    }
};

std::atomic<long> connections{0};
constexpr DWORD capacity=256*1024;
using ConnectionTag=std::array<BYTE,16>;
struct Lifetime {
    Handle stop{CreateEventW(nullptr,TRUE,FALSE,nullptr)};
    bool stopped() const { return WaitForSingleObject(stop.value,0)!=WAIT_TIMEOUT; }
};

class Channel final : public RuntimeClass<RuntimeClassFlags<ClassicCom>,IWTSVirtualChannelCallback> {
    ComPtr<IWTSVirtualChannel> channel;
    std::shared_ptr<Lifetime> life;
    ConnectionTag tag;
    Handle arrived{CreateEventW(nullptr,FALSE,FALSE,nullptr)};
    SRWLOCK lock=SRWLOCK_INIT;
    BYTE queue[capacity];
    DWORD head=0, used=0;
    std::atomic<bool> closed{false};
    std::atomic<bool> overflow{false};
    HMODULE module=nullptr;

    // One asynchronous pipe read runs alongside bounded writes. OnClose
    // may arrive before the last callback's wakeup. Drain those bytes first.
    void relay() {
        if (life->stopped()) return;
        Identity self;
        if (!self.read(GetCurrentProcess())) { TRACE_FAILURE(); return; }
#ifdef TOOLKIT_DEV
        auto name=std::wstring(LR"(\\.\pipe\1c-mcp-toolkit-dev1-)")+self.logon;
#else
        auto name=std::wstring(LR"(\\.\pipe\1c-mcp-toolkit-dvc1-)")+self.logon;
#endif
#ifdef TOOLKIT_ISOLATED_TEST_PIPE
        name+=L"-stand";
#elif defined(TOOLKIT_NATIVE_TEST_PIPE)
        name=L"\\\\.\\pipe\\1c-mcp-toolkit-native-"+std::to_wstring(GetCurrentProcessId());
#endif
        Handle pipe;
        const auto end=GetTickCount64()+3000;
        do {
            pipe.value=CreateFileW(name.c_str(),FILE_READ_DATA|FILE_WRITE_DATA|SYNCHRONIZE,
                0,nullptr,OPEN_EXISTING,FILE_FLAG_OVERLAPPED|SECURITY_SQOS_PRESENT|SECURITY_IDENTIFICATION,nullptr);
            if (pipe.valid()) break;
            auto err=GetLastError();
            if ((err!=ERROR_PIPE_BUSY && err!=ERROR_FILE_NOT_FOUND) || closed ||
                WaitForSingleObject(life->stop.value,50)!=WAIT_TIMEOUT) { TRACE_FAILURE(); return; }
        } while (GetTickCount64()<end);
        if (!pipe.valid() || !trusted(pipe.value,self)) { TRACE_FAILURE(); return; }
        // MCPI v2: the peer verifies mstsc before acknowledging the version.
        // Only then send the local tag, ahead of any untrusted DVC bytes.
        BYTE intro[]={'M','C','P','I',2,0,0,0};
        BYTE reply[sizeof(intro)]{},block[1500],batch[16384];
        Pending in(pipe.value,life->stop.value),out(pipe.value,life->stop.value);
        if (!out.transfer(true,intro,sizeof(intro),3000) ||
            !in.transfer(false,reply,sizeof(reply),3000) || memcmp(intro,reply,sizeof(intro)) ||
            !out.transfer(true,tag.data(),DWORD(tag.size()),3000)) { TRACE_FAILURE(); return; }
        HANDLE events[]={life->stop.value,in.event.value,arrived.value};
        for (;;) {
            if (life->stopped() || overflow) return;
            AcquireSRWLockExclusive(&lock);
            DWORD n=std::min<DWORD>(sizeof(batch),std::min(used,capacity-head));
            memcpy(batch,queue+head,n);
            used-=n;
            head=(head+n)%capacity;
            bool eof=closed && !used;
            ReleaseSRWLockExclusive(&lock);
            if (n && !out.transfer(true,batch,n,5000)) { TRACE_FAILURE(); return; }
            if (eof) return;
            if (!in.active && !in.begin(false,block,sizeof(block))) { TRACE_FAILURE(); return; }
            auto ready=WaitForMultipleObjects(ARRAYSIZE(events),events,FALSE,n?0:INFINITE);
            if (ready==WAIT_OBJECT_0+1) {
                DWORD count=0;
                if (!in.finish(count,0)) { TRACE_FAILURE(); return; }
                if (!closed && !life->stopped() && FAILED(channel->Write(count,block,nullptr))) return;
            } else if (ready!=WAIT_OBJECT_0+2 && ready!=WAIT_TIMEOUT) { TRACE_FAILURE(); return; }
        }
    }
    static DWORD WINAPI run(void* arg) {
        auto self=static_cast<Channel*>(arg);
        auto dll=self->module;
        HRESULT hr=CoInitializeEx(nullptr,COINIT_MULTITHREADED);
        if (SUCCEEDED(hr)) {
            try { self->relay(); } catch (...) {}
            if (!self->closed.exchange(true) || self->overflow) self->channel->Close();
            self->channel.Reset();
            CoUninitialize();
        }
        --connections;
        self->Release();
        FreeLibraryAndExitThread(dll,0);
    }
public:
    Channel(IWTSVirtualChannel* c,std::shared_ptr<Lifetime> state,ConnectionTag id)
        : channel(c),life(std::move(state)),tag(id) {}
    bool start() {
        if (!arrived.valid() || !GetModuleHandleExW(GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS,
            reinterpret_cast<LPCWSTR>(&run),&module)) return false;
        AddRef();
        Handle thread(CreateThread(nullptr,0,run,this,0,nullptr));
        if (thread.valid()) return true;
        Release();
        FreeLibrary(module);
        return false;
    }
    HRESULT STDMETHODCALLTYPE OnDataReceived(ULONG n,BYTE* p) override {
        if (!p || !n) return E_INVALIDARG;
        if (life->stopped()) return E_ABORT;
        AcquireSRWLockExclusive(&lock);
        bool ok=!closed && n<=capacity-used;
        if (ok) {
            DWORD tail=(head+used)%capacity;
            DWORD first=std::min(n,capacity-tail);
            memcpy(queue+tail,p,first);
            memcpy(queue,p+first,n-first);
            used+=n;
        } else if (!closed) {
            overflow=true;
            closed=true;
        }
        ReleaseSRWLockExclusive(&lock);
        SetEvent(arrived.value);
        return ok ? S_OK : E_ABORT;
    }
    HRESULT STDMETHODCALLTYPE OnClose() override {
        closed=true;
        SetEvent(arrived.value);
        return S_OK;
    }
};

class Listener final : public RuntimeClass<RuntimeClassFlags<ClassicCom>,IWTSListenerCallback> {
    Wrappers::SRWLock gate;
    std::shared_ptr<Lifetime> state;
    ConnectionTag tag{};
    bool connected=false,terminated=false;

    void retire() {
        if (state) SetEvent(state->stop.value);
        state.reset();
        tag={};
        connected=false;
    }
public:
    HRESULT begin(bool mark) {
        auto guard=gate.LockExclusive();
        if (terminated) return E_UNEXPECTED;
        if (connected) retire();
        if (!state) {
            try { state=std::make_shared<Lifetime>(); } catch (...) { return E_OUTOFMEMORY; }
            if (!state->stop.valid()) { state.reset(); return E_FAIL; }
        }
        // A DVC opened before Connected may carry a legacy form. It keeps its
        // zero tag even after Connected. Randomness failure has the same scope.
        if (mark && BCryptGenRandom(nullptr,tag.data(),ULONG(tag.size()),BCRYPT_USE_SYSTEM_PREFERRED_RNG)<0)
            tag={};
        connected=mark;
        return S_OK;
    }
    void disconnect(bool final) {
        auto guard=gate.LockExclusive();
        if (final) terminated=true;
        retire();
    }
    HRESULT STDMETHODCALLTYPE OnNewChannelConnection(IWTSVirtualChannel* c,BSTR,BOOL* accept,
                                                      IWTSVirtualChannelCallback** result) override {
        if (!c || !accept || !result) return E_POINTER;
        *accept=FALSE;
        *result=nullptr;
        // Snapshot both the event and the tag under the same lock. Never
        // reset a stop event: old callbacks must stay retired on reconnect.
        std::shared_ptr<Lifetime> current;
        ConnectionTag id;
        {
            auto guard=gate.LockShared();
            if (!state) return S_OK;
            current=state;
            id=tag;
        }
        if (++connections>8) { --connections; return S_OK; }
        auto ch=Make<Channel>(c,current,id);
        if (current->stopped()) { --connections; return S_OK; }
        if (!ch || !ch->start()) { --connections; return E_FAIL; }
        *result=ch.Detach();
        *accept=TRUE;
        return S_OK;
    }
};

class Plugin final : public RuntimeClass<RuntimeClassFlags<ClassicCom>,IWTSPlugin> {
    ComPtr<IWTSListener> listener;
    ComPtr<Listener> callback;
public:
    HRESULT STDMETHODCALLTYPE Initialize(IWTSVirtualChannelManager* manager) override {
        if (!manager) return E_POINTER;
        if (callback) return E_UNEXPECTED;
        callback=Make<Listener>();
        if (!callback) return E_OUTOFMEMORY;
        HRESULT hr=callback->begin(false);
        if (SUCCEEDED(hr))
#ifdef TOOLKIT_DEV
            hr=manager->CreateListener("MCPDEV1",0,callback.Get(),listener.ReleaseAndGetAddressOf());
#else
            hr=manager->CreateListener("MCPDVC1",0,callback.Get(),listener.ReleaseAndGetAddressOf());
#endif
        if (FAILED(hr)) callback->disconnect(true);
        return hr;
    }
    HRESULT STDMETHODCALLTYPE Connected() override {
        return callback ? callback->begin(true) : E_UNEXPECTED;
    }
    HRESULT STDMETHODCALLTYPE Disconnected(DWORD) override {
        if (callback) callback->disconnect(false);
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE Terminated() override {
        if (callback) callback->disconnect(true);
        listener.Reset();
        return S_OK;
    }
};
}

extern "C" __declspec(dllexport) HRESULT WINAPI VirtualChannelGetInstance(
    REFIID iid, ULONG* count,void** objects) {
    if (!count) return E_POINTER;
    if (iid!=__uuidof(IWTSPlugin)) return E_NOINTERFACE;
    if (!objects) { *count=1; return S_OK; }
    if (!*count) return E_INVALIDARG;
    *count=1;
    objects[0]=static_cast<IWTSPlugin*>(Make<Plugin>().Detach());
    return objects[0] ? S_OK : E_OUTOFMEMORY;
}
