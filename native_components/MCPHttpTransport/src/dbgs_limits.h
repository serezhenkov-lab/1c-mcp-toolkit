#pragma once
#include <chrono>
#include <cstdint>
#include <future>
#include <string>

namespace mcp {
// A file ping can contain two profiles. The complete DVC envelope, including
// escaped XML, has a smaller wire limit which is checked again after encoding.
constexpr size_t dbgsResponseLimit(bool ping,bool dvc) {
    return ping && !dvc ? 16u << 20 : 4u << 20;
}

struct DBGSResponse {
    int status=0;
    bool tooLarge=false;
    std::string body;
};

// cpp-httplib 0.18 reserves Content-Length unless a receiver is installed.
// Check both a declared length and the sum of all chunks before appending.
template<class Client,class Request>
DBGSResponse receiveDBGS(Client& client,Request request,size_t limit,
                         std::chrono::milliseconds timeout=std::chrono::seconds(8)) {
    using Clock=std::chrono::steady_clock;
    const auto deadline=Clock::now()+timeout;
    DBGSResponse reply;
    request.response_handler=[&](const auto& response) {
        reply.tooLarge=response.get_header_value_u64("Content-Length")>limit;
        return !reply.tooLarge;
    };
    request.content_receiver=[&](const char* data,size_t n,uint64_t,uint64_t) {
        if(n>limit-reply.body.size()) {
            reply.tooLarge=true;
            return false;
        }
        reply.body.append(data,n);
        return true;
    };
    // Socket read timeouts restart on each read. Enforce the caller's total
    // budget even during headers and join before the client can be reused.
    auto call=std::async(std::launch::async,[&] {
        if(Clock::now()>=deadline) return 0;
        auto response=client.send(request);
        return response?response->status:0;
    });
    if(call.wait_until(deadline)!=std::future_status::ready || Clock::now()>=deadline) {
        // The socket might have been opened just after the first stop.
        do { client.stop(); }
        while(call.wait_for(std::chrono::milliseconds(50))!=std::future_status::ready);
        return {};
    }
    reply.status=call.get();
    if(!reply.status || reply.tooLarge) reply.body.clear();
    return reply;
}
}
