#pragma once
#include <atomic>
#include <mutex>
#include <string>
#include <thread>

namespace mcp {
namespace dvc { enum class ReplyStatus; }
// One in-flight operation. Only the form thread calls the 1C API.
class DvcTransport {
public:
    ~DvcTransport() { Stop(); }
    bool Start(std::string channel, std::string database, std::string user, std::string details = {});
    bool Stop();
    std::string Next();
    dvc::ReplyStatus Reply(const std::string& id, std::string body, const std::string& outcome = {});
    bool Mark(const std::string& id, const std::string& state);
private:
#ifdef MCPHTTPTRANSPORT_DVC_TEST
    friend struct DvcQueueTest;
#endif
    void CloseQueue();
    std::string TakeReply(bool disconnected, bool& shortened);
    // A disconnect inside the loop can still have a writer. Only the final
    // exit closes admission. Drain after closing, including on protocol errors.
    template<class Serve,class Collect>
    void RunAndDrain(Serve serve,Collect collect) {
        try { serve(); }
        catch(...) {
            CloseQueue();
            collect(true);
            throw;
        }
        CloseQueue();
        collect(true);
    }
    void Expire(bool disconnected);
    bool HoldReady(const std::string& savedExit);
    void Run(std::string channel, std::string database, std::string user, std::string details);
    void Status(const std::string& value);
    std::thread worker_;
    std::atomic<bool> stop_{false};
    bool closed_=false; // read only after joining the worker
    std::mutex lifecycle_, mutex_;
    std::string status_, job_, id_, response_;
    std::string journal_, journalStream_, journalAck_;
    enum class Phase { None, Offered, Awaiting, Running, Finished, Replied, ExitSaved, ExitTaken, ExitCommitted };
    Phase phase_=Phase::None;
    bool notifyApproval_=false, notifyRunning_=false, invalidate_=false;
    bool shortAllowed_=false, shortQueued_=false;
    unsigned long long deadline_ = 0;
};
}
