#pragma once
#include <filesystem>
#include <fstream>
#include <mutex>

namespace dvc61 {
// One command per disposable directory. A restore process can only serve the saved reply.
inline std::filesystem::path workDir() {
    wchar_t path[MAX_PATH]{};
    auto n=GetEnvironmentVariableW(L"MCPQ61_RECEIPT",path,MAX_PATH);
    if(!n || n>=MAX_PATH) throw std::runtime_error("Missing test directory");
    return std::filesystem::path(path).parent_path();
}
inline bool publish(const std::filesystem::path& dir,const std::string& data) {
    auto tmp=dir/L"saved.tmp";
    HANDLE f=CreateFileW(tmp.c_str(),GENERIC_WRITE,0,nullptr,CREATE_NEW,FILE_ATTRIBUTE_NORMAL,nullptr);
    if(f==INVALID_HANDLE_VALUE) return false;
    DWORD written=0;
    bool ok=WriteFile(f,data.data(),DWORD(data.size()),&written,nullptr) &&
            written==data.size() && FlushFileBuffers(f);
    CloseHandle(f);
    return ok && MoveFileExW(tmp.c_str(),(dir/L"saved.json").c_str(),MOVEFILE_WRITE_THROUGH);
}
inline void serveDisk(Endpoint& io) {
    using Json=nlohmann::json;
    auto deadline=GetTickCount64()+235000;
    std::string first;
    while(first.empty() && GetTickCount64()<deadline) if(!io.read(first,true)) return;
    if(first.empty()) return;
    auto path=workDir()/L"saved.json";
    if(std::filesystem::file_size(path)>1500) return;
    std::ifstream input(path,std::ios::binary);
    std::string bytes((std::istreambuf_iterator<char>(input)),{});
    auto response=Json::parse(bytes);
    std::string key=response.at("id");
    Json expected={{"id",key},{"tool","execute_query"},{"params",{{"query",u8"ВЫБРАТЬ 42 КАК Ответ"}}}};
    if(key.empty() || response.at("request")!=expected || response.at("status")!=200) return;
    bool fetched=false;
    for(int count=0;count<8 && GetTickCount64()<deadline;) {
        std::string frame;
        if(!count) frame=std::move(first);
        else if(!io.read(frame,true)) return;
        if(frame.empty()) continue;
        ++count;
        auto msg=Json::parse(frame);
        if(fetched && msg==Json{{"ack",key}}) { recordReceipt(key); return; }
        if(msg==expected || msg==Json{{"fetch",key}}) {
            if(!io.send(bytes)) return;
            fetched=true;
        } else if(!io.send("rejected")) return;
    }
}
struct Flight;
inline std::mutex flightLock;
inline Flight* active=nullptr;
struct Flight {
    using Json=nlohmann::json;
    Endpoint& first;
    std::string id, saved;
    std::filesystem::path dir;
    bool disconnected=false;
    Json request;
    bool crash;
    Flight(Endpoint& io,const std::string& key,Json job,bool killTest):
        first(io),id(key),dir(workDir()),request(std::move(job)),crash(killTest) {
        if(std::filesystem::exists(dir/L"saved.json") || std::filesystem::exists(dir/L"saved.tmp"))
            throw std::runtime_error("Existing operation");
        std::lock_guard<std::mutex> guard(flightLock);
        if(active) throw std::runtime_error("Concurrent job");
        active=this;
    }
    ~Flight() {
        std::lock_guard<std::mutex> guard(flightLock);
        active=nullptr;
    }
    bool hold(int status,const std::string& body) {
        if(!saved.empty() || status!=200) return false;
        Json response={{"id",id},{"status",status},{"body",body}};
        if(!request.is_null()) response["request"]=request;
        saved=response.dump();
        if(saved.size()>1500 || !publish(dir,saved)) return false;
        if(!request.is_null()) {
            if(crash) { Sleep(30000); return false; }
            return true;
        }
        // The 1C callback still owns its pending response when the pipe breaks.
        auto limit=GetTickCount64()+20000;
        while(GetTickCount64()<limit) {
            std::string unexpected;
            if(!first.read(unexpected,true)) {
                disconnected=first.lastError==ERROR_PIPE_NOT_CONNECTED ||
                             first.lastError==ERROR_BROKEN_PIPE || first.lastError==ERROR_NO_DATA;
                break;
            }
            if(!unexpected.empty()) break;
        }
        return disconnected;
    }
    void recover(const Json& job,int status,const std::string& body) {
        if(!disconnected || saved!=Json{{"id",id},{"status",status},{"body",body}}.dump()) return;
        first.close();
        auto limit=GetTickCount64()+145000;
        while(GetTickCount64()<limit) {
            Sleep(500);
            Endpoint next(first.local);
            if(!next.h || !next.send(hello61)) continue;
            for(int i=0;i<8 && GetTickCount64()<limit;) {
                std::string frame;
                if(!next.read(frame)) return;
                if(frame.empty()) continue;
                ++i;
                auto msg=Json::parse(frame);
                if(msg==Json{{"ack",id}}) {
                    recordReceipt(id);
                    return;
                }
                // Neither a repeated request nor a conflicting one reaches HandleRequest.
                if(msg==job || msg==Json{{"fetch",id}}) {
                    if(!next.send(saved)) return;
                } else if(!next.send("rejected")) return;
            }
            return;
        }
    }
};
inline bool holdResult(int status,const std::string& body) {
    std::lock_guard<std::mutex> guard(flightLock);
    try { return !active || active->hold(status,body); }
    catch(...) { return false; }
}
}
