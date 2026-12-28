#pragma once
#include "dvc_wire.h"
#include <shlobj.h>
#include <wincrypt.h>
#include <bcrypt.h>
#include <nlohmann/json.hpp>
#include <set>
#include <vector>
#include <memory>

namespace mcp::dvc {
using Json=nlohmann::json;

inline Json parse(const std::string& raw) {
    check(!raw.empty() && raw[0]=='{' && raw.find('\0')==std::string::npos);
    std::vector<std::set<std::string>> keys;
    auto result=Json::parse(raw,[&](int depth,Json::parse_event_t event,Json& v) {
        using E=Json::parse_event_t;
        check(depth<=64);
        if(event==E::object_start) keys.emplace_back();
        if(event==E::key) check(keys.back().insert(v.get<std::string>()).second);
        if(event==E::object_end) keys.pop_back();
        return true;
    });
    check(result.is_object());
    return result;
}

template<class Link>
bool closeSession(Link& link,Wire& wire,const Json& gen,bool confirm) {
    const auto until=GetTickCount64()+600;
    link.beginClose(until);
    wire.send(link,Close,gen.dump());
    if(!confirm) return false;
    while(GetTickCount64()<until) {
        unsigned char kind;
        std::string raw;
        if(!wire.next(kind,raw)) {
            link.receive(wire.stream,20);
            continue;
        }
        auto msg=parse(raw);
        if(kind==Ping && msg.at("generation")==gen.at("generation")) continue;
        return kind==Closed && msg==gen;
    }
    return false;
}

inline std::string sha(const std::string& s) {
    unsigned char hash[32];
    // Older terminal servers lack the one-shot BCryptHash entry point.
    check(s.size()<=MAXDWORD,"hash_failed");
    BCRYPT_ALG_HANDLE alg=nullptr;
    check(BCryptOpenAlgorithmProvider(&alg,BCRYPT_SHA256_ALGORITHM,nullptr,0)>=0,"hash_failed");
    BCRYPT_HASH_HANDLE ctx=nullptr;
    bool ok=BCryptCreateHash(alg,&ctx,nullptr,0,nullptr,0,0)>=0;
    if(ok && !s.empty())
        ok=BCryptHashData(ctx,reinterpret_cast<PUCHAR>(const_cast<char*>(s.data())),ULONG(s.size()),0)>=0;
    if(ok) ok=BCryptFinishHash(ctx,hash,sizeof hash,0)>=0;
    if(ctx) BCryptDestroyHash(ctx);
    BCryptCloseAlgorithmProvider(alg,0);
    check(ok,"hash_failed");
    const char* digits="0123456789abcdef";
    std::string result;
    for(auto b:hash) { result+=digits[b>>4]; result+=digits[b&15]; }
    return result;
}

inline std::string uuid() {
    GUID id{};
    wchar_t buffer[39]{};
    check(SUCCEEDED(CoCreateGuid(&id)) && StringFromGUID2(id,buffer,39)==39,"uuid_failed");
    std::string result;
    for(int i=1;i<=36;++i) result+=char(towlower(buffer[i]));
    return result;
}

inline bool validUuid(const std::string& s) {
    if(s.size()!=36 || s=="00000000-0000-0000-0000-000000000000") return false;
    for(size_t i=0;i<36;i++) {
        if(i==8 || i==13 || i==18 || i==23) { if(s[i]!='-') return false; }
        else if(!isdigit((unsigned char)s[i]) && !(s[i]>='a' && s[i]<='f')) return false;
    }
    return true;
}

// The filename is derived only from local identities. Bind DPAPI to it so
// exchanging two encrypted records cannot transfer ownership.
class Record {
    Handle lock;
    std::wstring path;
    std::string entropy;

    std::string protect(const std::string& data,bool seal) {
        DATA_BLOB input{DWORD(data.size()),(BYTE*)data.data()},salt{DWORD(entropy.size()),(BYTE*)entropy.data()},out{};
        check(seal ? CryptProtectData(&input,nullptr,&salt,nullptr,nullptr,CRYPTPROTECT_UI_FORBIDDEN,&out)
                   : CryptUnprotectData(&input,nullptr,&salt,nullptr,nullptr,CRYPTPROTECT_UI_FORBIDDEN,&out),
                   "storage_unavailable");
        std::unique_ptr<void,decltype(&LocalFree)> guard(out.pbData,LocalFree);
        return std::string((char*)out.pbData,out.cbData);
    }
public:
    Json data;
    explicit Record(const std::string& name):entropy(sha(name)) {
        wchar_t folder[MAX_PATH]{};
        check(SUCCEEDED(SHGetFolderPathW(nullptr,CSIDL_LOCAL_APPDATA|CSIDL_FLAG_CREATE,nullptr,0,folder)),
              "storage_unavailable");
#ifdef TOOLKIT_DEV
        std::wstring dir=std::wstring(folder)+L"\\MCPToolkit-DEV1";
#else
        std::wstring dir=std::wstring(folder)+L"\\MCPToolkit-DVC1";
#endif
        check(CreateDirectoryW(dir.c_str(),nullptr) || GetLastError()==ERROR_ALREADY_EXISTS,"storage_unavailable");
        check(!(GetFileAttributesW(dir.c_str())&FILE_ATTRIBUTE_REPARSE_POINT),"storage_unavailable");
        path=dir+L"\\"+std::wstring(entropy.begin(),entropy.end());
        lock.value=CreateFileW((path+L".lock").c_str(),GENERIC_WRITE,0,nullptr,OPEN_ALWAYS,FILE_FLAG_OPEN_REPARSE_POINT,nullptr);
        check(lock.value!=INVALID_HANDLE_VALUE,"profile_busy");
        Handle file;
        file.value=CreateFileW(path.c_str(),GENERIC_READ,0,nullptr,OPEN_EXISTING,FILE_FLAG_OPEN_REPARSE_POINT,nullptr);
        if(file.value==INVALID_HANDLE_VALUE && GetLastError()==ERROR_FILE_NOT_FOUND) return;
        DWORD n=GetFileSize(file.value,nullptr),got=0;
        check(n>0 && n<=2*maxResult+32768,"storage_unavailable");
        std::string bytes(n,'\0');
        check(ReadFile(file.value,bytes.data(),n,&got,nullptr) && n==got,"storage_unavailable");
        data=parse(protect(bytes,false));
    }
    void save() {
        auto bytes=protect(data.dump(),true);
        auto tmp=path+L".new";
        {
            Handle file;
            file.value=CreateFileW(tmp.c_str(),GENERIC_WRITE,0,nullptr,CREATE_ALWAYS,FILE_FLAG_OPEN_REPARSE_POINT,nullptr);
            DWORD n=0;
            check(file.value!=INVALID_HANDLE_VALUE &&
                  WriteFile(file.value,bytes.data(),DWORD(bytes.size()),&n,nullptr) && n==bytes.size() &&
                  FlushFileBuffers(file.value),"storage_unavailable");
        }
        check(MoveFileExW(tmp.c_str(),path.c_str(),MOVEFILE_REPLACE_EXISTING|MOVEFILE_WRITE_THROUGH),"storage_unavailable");
    }
};

inline std::string principal(const std::string& db,const std::string& user) {
    Record record("principal/"+db+"/"+user);
    if(record.data.is_null()) {
        record.data={{"principal_id",uuid()}};
        record.save();
    }
    return record.data.at("principal_id");
}
}
