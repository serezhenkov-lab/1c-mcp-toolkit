// Compile in a separate executable. No test hooks in the deployed DLL.
#include "dvc_store.h"
#include <iostream>

using namespace mcp::dvc;

struct Buffer {
    std::string data;
    void write(const char* p,size_t n,ULONGLONG) { data.append(p,n); }
};

struct CloseLink : Buffer {
    bool closing=false;
    void beginClose(ULONGLONG) { closing=true; }
    bool receive(std::string&,DWORD) { throw Disconnected{ERROR_BROKEN_PIPE}; }
};

template<class F> void reject(F attempt) {
    try { attempt(); }
    catch (const Rejected&) { return; }
    catch (const Json::exception&) { return; }
    throw std::runtime_error("invalid input accepted");
}

int main() {
    const Json gen={{"generation",uuid()}};
    for(int mode=0;mode<4;mode++) {
        Wire worker,peer;
        CloseLink link;
        Buffer input;
        if(mode!=3) peer.send(input,Closed,mode==1?"{}":gen.dump());
        worker.stream=input.data;
        try {
            bool ok=closeSession(link,worker,gen,mode!=2);
            check(ok==(mode==0) && mode!=3);
        } catch(const Disconnected&) { check(mode==3); }
        check(link.closing && link.data.size()>24 && link.data[5]==Close && parse(link.data.substr(24))==gen);
    }
    check(validUuid(uuid()));
    check(sha("")=="e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855");
    check(sha("abc")=="ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad");
    reject([]{ parse(R"({"p":{"x":1,"x":2}})"); });
    reject([]{ parse(R"({"a":1} {})"); });
    reject([]{ parse(std::string("{\"a\":\"")+"\xff\"}"); });
    reject([]{ parse("{\"a\":"+std::string(66,'[')+"0"+std::string(66,']')+"}"); });
    Buffer buf;
    Wire writer;
    const std::string body=std::string(maxRequest,'a');
    // The terminal sends RESULT and receives REQUEST. Reuse its large
    // frame encoder and switch the type byte for the receive-side test.
    writer.send(buf,Result,body);
    for(size_t offset=0;offset<buf.data.size();offset+=fragment+24) buf.data[offset+5]=Request;
    writer.send(buf,Ping,"{}");
    for(size_t stride:{1, 23, 24, 1500, 16408, 65536}) {
        Wire reader;
        unsigned char type;
        std::string json;
        int n=0;
        for(size_t i=0;i<buf.data.size();i+=stride) {
            reader.stream.append(buf.data,i,stride);
            while(reader.next(type,json)) {
                if(!n++) check(type==Request && json==body);
                else check(type==Ping && json=="{}");
            }
        }
        check(n==2 && reader.stream.empty());
    }
    for(size_t index: {0,4,5,6,7,8,12,16,20,16408+5,16408+15,16408+19}) {
        Wire corrupted;
        corrupted.stream=buf.data;
        corrupted.stream[index]^=0x40;
        reject([&]{ unsigned char type; std::string json; corrupted.next(type,json); });
    }
    reject([&]{ writer.send(buf,Ping,std::string(fragment+1,'a')); });
    writer.send(buf,Result,std::string(maxResult+4096,'b'));
    reject([&]{ writer.send(buf,Result,std::string(maxResult+4097,'b')); });
    std::cout<<"DVC/1 framing, limits, strict JSON and digest OK\n";
}
