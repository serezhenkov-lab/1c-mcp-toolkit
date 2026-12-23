#include "protocol.h"
#include <wtsapi32.h>
#include <chrono>
#include <cstdio>
#include <sstream>
#include <iostream>
#include <algorithm>
#pragma comment(lib,"wtsapi32.lib")
using namespace bench;
using Clock=std::chrono::steady_clock;
double elapsed(Clock::time_point start) {
    return std::chrono::duration<double,std::milli>(Clock::now()-start).count();
}

struct Reassembly {
    Bytes data;
    DWORD total=0;
    bool append(const BYTE* p,DWORD n) {
        DWORD len,flags;
        check(n>8,"short fragment");
        memcpy(&len,p,4);
        memcpy(&flags,p+4,4);
        if (data.empty()) {
            check((flags&1) && len<=limit+sizeof(Header),"first fragment");
            total=len;
        } else check(!(flags&1),"duplicate first fragment");
        check(n-8<=total-data.size(),"oversize fragment");
        data.insert(data.end(),p+8,p+n);
        check(bool(flags&2)==(data.size()==total),"last fragment");
        return data.size()==total;
    }
};

void wincheck(bool ok,const char* op) {
    if (!ok) {
        DWORD code=GetLastError();
        throw std::runtime_error(std::string(op)+" Win32 "+std::to_string(code));
    }
}

struct Remote {
    HANDLE h=nullptr;
    ~Remote() { if(h) WTSVirtualChannelClose(h); }
    Bytes exchange(Bytes& tx) {
        ULONG n=0;
        auto start=Clock::now();
        wincheck(WTSVirtualChannelWrite(h,(PCHAR)tx.data(),ULONG(tx.size()),&n),"Write");
        check(n==tx.size(),"short write");
        Reassembly rx;
        BYTE buf[limit+sizeof(Header)+8];
        do {
            int wait=10000-int(elapsed(start));
            check(wait>0,"timeout");
            wincheck(WTSVirtualChannelRead(h,wait,(PCHAR)buf,sizeof(buf),&n),"Read");
            check(n>0,"read timeout");
        } while(!rx.append(buf,n));
        return std::move(rx.data);
    }
};

// Exercise the actual DLL through its exported COM entry point without mstsc.
struct Mock final : RuntimeClass<RuntimeClassFlags<ClassicCom>,IWTSVirtualChannelManager,IWTSListener,IWTSVirtualChannel> {
    ComPtr<IWTSListenerCallback> listener;
    Bytes result;
    HRESULT STDMETHODCALLTYPE GetConfiguration(IPropertyBag**) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE CreateListener(const char* channel,ULONG,IWTSListenerCallback* cb,IWTSListener** out) override {
        if(strcmp(channel,bench::name)) return E_INVALIDARG;
        listener=cb;
        *out=this;
        AddRef();
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE Write(ULONG n,BYTE* p,IUnknown*) override {
        Reassembly rx;
        for(ULONG i=0;i<n;i+=1600) {
            ULONG size=std::min(1600ul,n-i);
            DWORD head[]={n,(i==0?1u:0u)|(i+size==n?2u:0u)};
            BYTE buf[1608];
            memcpy(buf,head,8);
            memcpy(buf+8,p+i,size);
            rx.append(buf,size+8);
        }
        result=std::move(rx.data);
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE Close() override { return S_OK; }
};

struct Local {
    ComPtr<Mock> mock;
    ComPtr<IWTSPlugin> plugin;
    ComPtr<IWTSVirtualChannelCallback> callback;
    void init() {
        HMODULE dll=LoadLibraryW(L".\\Mcp061.dll");
        wincheck(dll!=nullptr,"LoadLibrary");
        using Entry=HRESULT(WINAPI*)(REFIID,ULONG*,void**);
        auto entry=reinterpret_cast<Entry>(GetProcAddress(dll,"VirtualChannelGetInstance"));
        ULONG count=0;
        void* obj=nullptr;
        check(entry && entry(__uuidof(IWTSPlugin),&count,nullptr)==S_OK && count==1 &&
              entry(__uuidof(IWTSPlugin),&count,&obj)==S_OK,"entry");
        plugin.Attach(static_cast<IWTSPlugin*>(obj));
        mock=Make<Mock>();
        BOOL ok=FALSE;
        check(plugin->Initialize(mock.Get())==S_OK && plugin->Connected()==S_OK &&
              mock->listener->OnNewChannelConnection(mock.Get(),nullptr,&ok,&callback)==S_OK && ok,"connect");
        Header h{magic,1,1024,1024,0};
        auto bad=encode(h,payload(h));
        bad.back()^=1;
        check(FAILED(callback->OnDataReceived(ULONG(bad.size()),bad.data())) &&
              FAILED(callback->OnDataReceived(2,bad.data())),"invalid frames accepted");
    }
    Bytes exchange(Bytes& tx) {
        check(callback->OnDataReceived(ULONG(tx.size()),tx.data())==S_OK,"callback");
        return std::move(mock->result);
    }
    ~Local() {
        if(callback) callback->OnClose();
        if(plugin) { plugin->Disconnected(0); plugin->Terminated(); }
    }
};

int main(int argc,char** argv) {
    bool test=argc==2 && !strcmp(argv[1],"--self-test");
    if(!test && (argc!=2 || strcmp(argv[1],"--rdp"))) return 2;
    std::ostringstream csv;
    csv<<"seq,terminal_bytes,pc_bytes,noise,zip,warmup,tx_frame,rx_frame,ms\n";
    DWORD seq=0;
    int status=0;
    try {
        Local local;
        Remote remote;
        if(test) local.init();
        else {
            auto start=Clock::now();
            remote.h=WTSVirtualChannelOpenEx(WTS_CURRENT_SESSION,const_cast<char*>(bench::name),WTS_CHANNEL_OPTION_DYNAMIC);
            wincheck(remote.h!=nullptr,"Open MCP061");
            fprintf(stderr,"Open %.3f ms\n",elapsed(start));
        }
        struct Pair { DWORD up,down,kind; };
        const Pair cases[]={{1,1,0},{4,1,0},{1,4,0},{16,1,0},{1,16,0},{32,1,0},{1,32,0},
                            {64,1,0},{1,64,0},{64,64,0},{64,64,Noise}};
        for(auto c:cases) {
            double times[2][20]{};
            fprintf(stderr,"Terminal %lu KiB / PC %lu KiB (%s)\n",c.up,c.down,c.kind?"noise":"rows");
            for(int i=0;i<=20;++i) {
                ++seq;
                for(DWORD k=0;k<2;++k) {
                    DWORD zip=k^(i&1);
                    Header h{magic,seq,c.up*1024,c.down*1024,c.kind|zip};
                    auto data=payload(h);
                    auto start=Clock::now();
                    auto tx=encode(h,std::move(data));
                    auto rx=test?local.exchange(tx):remote.exchange(tx);
                    auto response=verify(rx.data(),rx.size(),true);
                    double ms=elapsed(start);
                    h.flags|=Reply;
                    check(!memcmp(&h,&response,sizeof(h)),"wrong reply");
                    if(test && zip && !c.kind && c.up==64) check(tx.size()<h.up,"no compression");
                    csv<<seq<<','<<h.up<<','<<h.down<<','<<bool(c.kind)<<','<<zip<<','<<(i==0)
                       <<','<<tx.size()<<','<<rx.size()<<','<<std::fixed<<ms<<'\n';
                    if(i) times[zip][i-1]=ms;
                }
            }
            for(int z=0;z<2;++z) {
                auto t=times[z];
                std::sort(t,t+20);
                fprintf(stderr,"  %s median %.3f p95 %.3f ms\n",z?"XPRESS":"plain",t[9],t[18]);
            }
        }
    } catch(const std::exception& e) {
        fprintf(stderr,"ERROR pair %lu: %s\n",seq,e.what());
        status=1;
    }
    if(test) fprintf(stderr,"LOCAL ONLY: %lu pairs\n",seq);
    else std::cout<<csv.str()<<std::flush;
    return status;
}
