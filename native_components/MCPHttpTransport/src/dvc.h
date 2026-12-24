#pragma once
#include <atomic>
#include <mutex>
#include <string>
#include <thread>

namespace mcp {
// One in-flight operation. Only the form thread calls the 1C API.
class DvcTransport {
public:
    ~DvcTransport() { Stop(); }
    bool Start(std::string channel, std::string database, std::string user, std::string details = {});
    bool Stop();
    std::string Next();
    bool Reply(const std::string& id, std::string body);
    bool Mark(const std::string& id, const std::string& state);
private:
    void ExpireCode(bool disconnected);
    void Run(std::string channel, std::string database, std::string user, std::string details);
    void Status(const std::string& value);
    std::thread worker_;
    std::atomic<bool> stop_{false};
    bool closed_=false; // read only after joining the worker
    std::mutex lifecycle_, mutex_;
    std::string status_, job_, id_, response_;
    enum class Phase { None, Offered, Awaiting, Running, Finished };
    Phase phase_=Phase::None;
    bool notifyApproval_=false, notifyRunning_=false, invalidate_=false;
    unsigned long long deadline_ = 0;
};
}
