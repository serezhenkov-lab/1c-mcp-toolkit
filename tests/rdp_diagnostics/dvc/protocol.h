#pragma once
#define NOMINMAX
#include <windows.h>
#include <tsvirtualchannels.h>
#include <wrl.h>
#include <compressapi.h>
#include <vector>
#include <stdexcept>
#include <string>
#include <cstring>
#pragma comment(lib,"cabinet.lib")

namespace bench {
using namespace Microsoft::WRL;
using Bytes = std::vector<BYTE>;
constexpr char name[] = "MCP061";
constexpr DWORD magic = 0x31435644;
constexpr DWORD limit = 65536;
struct Header {
    DWORD tag, seq, up, down, flags;
};
static_assert(sizeof(Header)==20);
enum : DWORD { Zip=1, Noise=2, Reply=4, Packed=8 };

inline void check(bool ok, const char* message) {
    if (!ok) throw std::runtime_error(message);
}

// Same deterministic payload in both modes, different data in each direction.
inline Bytes payload(const Header& h) {
    bool reply = h.flags & Reply;
    Bytes data(reply ? h.down : h.up);
    DWORD seed = h.seq ^ (reply ? 0x32678432u : 0xab123412u);
    const char row[] = "{\"item\":\"Product-000000\",\"warehouse\":\"Main\",\"amount\":00000},";
    for (size_t i=0; i<data.size(); ++i) {
        seed = seed * 1664525u + 1013904223u;
        char c = row[i % (sizeof(row)-1)];
        data[i] = (h.flags & Noise) ? BYTE(seed>>24) : BYTE(c=='0' ? '0'+(seed>>24)%10 : c);
    }
    return data;
}

inline Bytes encode(Header h, Bytes data) {
    if (h.flags & Zip) {
        Bytes tmp(data.size());
        COMPRESSOR_HANDLE codec{};
        check(CreateCompressor(COMPRESS_ALGORITHM_XPRESS,nullptr,&codec), "CreateCompressor");
        SIZE_T n=0;
        BOOL ok=Compress(codec,data.data(),data.size(),tmp.data(),tmp.size(),&n);
        DWORD err=GetLastError();
        CloseCompressor(codec);
        check(ok || err==ERROR_INSUFFICIENT_BUFFER,"Compress");
        if (ok && n<data.size()) {
            tmp.resize(n);
            data.swap(tmp);
            h.flags |= Packed;
        }
    }
    Bytes packet(sizeof(h)+data.size());
    memcpy(packet.data(),&h,sizeof(h));
    memcpy(packet.data()+sizeof(h),data.data(),data.size());
    return packet;
}

inline Header verify(const BYTE* p, size_t n, bool reply) {
    Header h{};
    check(p && n>sizeof(h) && n<=limit+sizeof(h),"frame size");
    memcpy(&h,p,sizeof(h));
    check(h.tag==magic && h.seq && h.up && h.down && h.up<=limit && h.down<=limit &&
          h.flags<16 && bool(h.flags & Reply)==reply,"frame header");
    p+=sizeof(h);
    n-=sizeof(h);
    auto expected=payload(h);
    Bytes raw;
    if (h.flags & Packed) {
        check((h.flags & Zip) && n<expected.size(),"invalid compression");
        raw.resize(expected.size());
        DECOMPRESSOR_HANDLE codec{};
        check(CreateDecompressor(COMPRESS_ALGORITHM_XPRESS,nullptr,&codec),"CreateDecompressor");
        SIZE_T count=0;
        BOOL ok=Decompress(codec,p,n,raw.data(),raw.size(),&count);
        CloseDecompressor(codec);
        check(ok && count==raw.size(),"Decompress");
        p=raw.data();
        n=count;
        h.flags &= ~Packed;
    }
    check(n==expected.size() && !memcmp(p,expected.data(),n),"payload mismatch");
    return h;
}
}
