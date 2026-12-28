#pragma once
#include <windows.h>
#include <wtsapi32.h>
#include <pchannel.h>
#include <algorithm>
#include <atomic>
#include <string>
#include <utility>
#include <cstdint>

namespace mcp::dvc {
enum Kind : unsigned char {
    Hello=1, Welcome, Resume, State, Synced, Ready, Request, Result,
    Ack, Ping, Pong, Error, Close, Closed, Progress, Bound, Reconciled=17,
    DebugRequest, DebugResponse
};
constexpr unsigned fragment=16384, maxRequest=1<<20, maxResult=4<<20;
struct Disconnected { DWORD error; };
struct Rejected { const char* reason; };
inline void check(bool valid, const char* why="protocol_error") {
    if (!valid) throw Rejected{why};
}
inline void io(bool valid) {
    if (!valid) throw Disconnected{GetLastError()};
}

struct Handle {
    HANDLE value=nullptr;
    ~Handle() { if(value && value!=INVALID_HANDLE_VALUE) CloseHandle(value); }
    Handle() = default;
    Handle(const Handle&)=delete;
};

// The queried file handle belongs to WTS. Drain pending I/O before closing it.
class Channel {
    struct Owner {
        HANDLE channel=nullptr;
        ~Owner() { if(channel) WTSVirtualChannelClose(channel); }
    } owner;
    HANDLE file=nullptr;
    Handle readable, writable;
    OVERLAPPED read{};
    bool pending=false;
    char buffer[CHANNEL_PDU_LENGTH]{};
    const std::atomic<bool>& stop;
    ULONGLONG closingUntil=0;
    void cancel(OVERLAPPED& op) {
        CancelIoEx(file,&op);
        DWORD bytes;
        GetOverlappedResult(file,&op,&bytes,TRUE);
    }
public:
    explicit Channel(const std::atomic<bool>& stopped):stop(stopped) {
#ifdef TOOLKIT_DEV
        char name[]="MCPDEV1";
#else
        char name[]="MCPDVC1";
#endif
        owner.channel=WTSVirtualChannelOpenEx(WTS_CURRENT_SESSION,name,WTS_CHANNEL_OPTION_DYNAMIC);
        io(owner.channel!=nullptr);
        PVOID p=nullptr;
        DWORD n=0;
        io(WTSVirtualChannelQuery(owner.channel,WTSVirtualFileHandle,&p,&n));
        if (n==sizeof(HANDLE)) file=*static_cast<HANDLE*>(p);
        WTSFreeMemory(p);
        io(file && file!=INVALID_HANDLE_VALUE);
        readable.value=CreateEventW(nullptr,TRUE,FALSE,nullptr);
        writable.value=CreateEventW(nullptr,TRUE,FALSE,nullptr);
        io(readable.value && writable.value);
    }
    ~Channel() { if(pending) cancel(read); }

    bool receive(std::string& stream,DWORD wait) {
        DWORD n=0;
        if(!pending) {
            read={};
            read.hEvent=readable.value;
            ResetEvent(read.hEvent);
            if(!ReadFile(file,buffer,sizeof buffer,&n,&read)) {
                io(GetLastError()==ERROR_IO_PENDING);
                pending=true;
            }
        }
        if(pending) {
            if(WaitForSingleObject(read.hEvent,wait)==WAIT_TIMEOUT) return false;
            pending=false;
            io(GetOverlappedResult(file,&read,&n,FALSE));
        }
        if(!n) throw Disconnected{ERROR_BROKEN_PIPE};
        CHANNEL_PDU_HEADER h{};
        check(n>sizeof h,"bad_fragment");
        memcpy(&h,buffer,sizeof h);
        // The plugin caps IWTSVirtualChannel::Write at 1500 (one PDU).
        check((h.flags&3)==3 && h.length==n-sizeof h && h.length<=1500,"bad_fragment");
        stream.append(buffer+sizeof h,h.length);
        return true;
    }

    // Only the worker enters this final phase. Normal writes remain cancellable.
    void beginClose(ULONGLONG until) { closingUntil=until; }
    void write(const char* data,size_t size,ULONGLONG until) {
        if(closingUntil) until=std::min(until,closingUntil);
        while(size) {
            if((stop && !closingUntil) || GetTickCount64()>=until) throw Disconnected{ERROR_TIMEOUT};
            DWORD n=0, len=static_cast<DWORD>(std::min<size_t>(size,1500));
            OVERLAPPED op{};
            op.hEvent=writable.value;
            ResetEvent(op.hEvent);
            if(!WriteFile(file,data,len,&n,&op)) {
                io(GetLastError()==ERROR_IO_PENDING);
                auto end=std::min<ULONGLONG>(until,GetTickCount64()+5000);
                while(WaitForSingleObject(op.hEvent,50)==WAIT_TIMEOUT) {
                    if((stop && !closingUntil) || GetTickCount64()>=end) {
                        cancel(op);
                        throw Disconnected{ERROR_TIMEOUT};
                    }
                }
                io(GetOverlappedResult(file,&op,&n,FALSE));
            }
            if(!n || n>len) throw Disconnected{ERROR_WRITE_FAULT};
            size-=n;
            data+=n;
        }
    }
};

inline uint32_t word(const char* p) {
    uint32_t v;
    memcpy(&v,p,4);
    return _byteswap_ulong(v);
}
inline void put(std::string& out,uint32_t v) {
    v=_byteswap_ulong(v);
    out.append(reinterpret_cast<char*>(&v),4);
}

struct Wire {
    bool debugRelay=false;
    uint32_t incoming=0, outgoing=0, total=0;
    unsigned char kind=0;
    std::string stream, partial;
    ULONGLONG began=0, last=GetTickCount64();

    template<class Sink>
    void send(Sink& channel,Kind type,const std::string& json) {
        const auto limit=type==DebugResponse?maxResult:(type==Result?maxResult+4096:fragment);
        check(!json.empty() && json.size()<=limit && ++outgoing);
        auto until=GetTickCount64()+30000;
        for(unsigned offset=0;offset<json.size();offset+=fragment) {
            unsigned size=std::min(fragment,unsigned(json.size())-offset);
            std::string block("MCPD\1");
            block.push_back(char(type));
            block.append(2,'\0');
            put(block,outgoing);
            put(block,unsigned(json.size()));
            put(block,offset);
            put(block,size);
            block.append(json,offset,size);
            channel.write(block.data(),block.size(),until);
        }
    }

    bool next(unsigned char& type,std::string& json) {
        if(!stream.empty() && !began) began=GetTickCount64();
        while(stream.size()>=24) {
            auto h=stream.data();
            unsigned char k=h[5];
            unsigned t=word(h+12),off=word(h+16),n=word(h+20);
            check(!memcmp(h,"MCPD\1",5) && k>=1 && k<=(debugRelay?DebugRequest:Reconciled) && !h[6] && !h[7]);
            check(incoming!=UINT32_MAX && word(h+8)==incoming+1 &&
                  t<=(k==DebugRequest?400u*1024:(k==Request?maxRequest:fragment)) && off==partial.size() && off<t &&
                  n==std::min(fragment,t-off) && (!off || (k==kind && t==total)),"bad_fragment");
            if(stream.size()<24+n) return false;
            kind=k;
            total=t;
            partial.append(stream,24,n);
            stream.erase(0,24+n);
            if(partial.size()==total) {
                ++incoming;
                began=0;
                type=kind;
                json.clear();
                partial.swap(json);
                return true;
            }
        }
        return false;
    }
};
}
