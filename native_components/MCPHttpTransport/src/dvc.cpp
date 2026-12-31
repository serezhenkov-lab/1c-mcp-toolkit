#include "dvc.h"
#include "dvc_result.h"
#include "dvc_debug_ui.h"
#include <functional>
#include <future>

namespace mcp {
using namespace dvc;

Json ContactLocalDBGS(int port,const Json& request);

// Keep HTTP work off the form thread and the wire pump. Futures belong to
// one connection. A late reply cannot reach the next generation.
class DebugRelay {
    DebugUI ui;
    int endpoint=0;
    std::vector<std::future<std::string>> pending;
#ifdef MCPHTTPTRANSPORT_DVC_TEST
    friend void disconnectDuringDebug(std::future<std::string>,std::function<void()>);
#endif
public:
    ~DebugRelay() {
        // Join before inspecting ownership, including a late attach response.
        // A forced drop has already revoked the form queue in run().
        pending.clear();
        try {
            auto cleanup=ui.cleanup();
            if(endpoint && !cleanup.is_null()) ContactLocalDBGS(endpoint,cleanup);
        } catch(...) {} // best effort if the local service is already gone
    }

    template<class Serve,class Revoke>
    static void run(Serve serve,Revoke revoke) {
        DebugRelay relay;
        try { serve(relay); }
        catch(...) {
            // Destroying the last async future can wait for a long dbgs ping.
            // Revoke form admission first, while this generation is still ours.
            revoke();
            throw;
        }
    }

    void submit(int port,Json request,bool allowAlias) {
        const bool retain=request.contains("retain");
        check(request.size()==(retain?6:5) && validUuid(request.at("id")) &&
              (!retain || (request.at("cmd")=="setMeasureMode" && request.at("retain")==true)) &&
              request.at("cmd").is_string() && request.at("dbgui").is_string() &&
              request.at("body").is_string() && pending.size()<3);
        endpoint=port;
        pending.push_back(std::async(std::launch::async,[this,port,allowAlias,m=std::move(request)] {
            Json reply={{"generation",m.at("generation")},{"id",m.at("id")}};
            try {
                // Never create an interface we cannot safely detach on disconnect.
                if(m.at("cmd")=="attachDebugUI" && !DebugUI::canAttach(m,allowAlias)) {
                    reply["error"]="debug_service_unavailable";
                    return reply.dump();
                }
                auto result=ContactLocalDBGS(port,m);
                ui.observed(m,result,allowAlias);
                if(result.contains("status")) {
                    reply["status"]=result.at("status");
                    reply["body"]=std::move(result.at("body"));
                    auto encoded=reply.dump();
                    if(encoded.size()<=maxResult) return encoded;
                    reply["error"]="debug_response_too_large";
                } else if(result.contains("error") && result.at("error")=="debug_response_too_large") {
                    reply["error"]="debug_response_too_large";
                } else reply["error"]="debug_service_unavailable";
            } catch(...) { reply["error"]="debug_service_unavailable"; }
            reply.erase("status");
            reply.erase("body");
            return reply.dump();
        }));
    }

    void flush(Wire& wire,Channel& link) {
        for(auto it=pending.begin();it!=pending.end();) {
            if(it->wait_for(std::chrono::milliseconds(0))!=std::future_status::ready) {++it;continue;}
            wire.send(link,DebugResponse,it->get());
            it=pending.erase(it);
        }
    }
};

#ifdef MCPHTTPTRANSPORT_DVC_TEST
void disconnectDuringDebug(std::future<std::string> ping,std::function<void()> revoke) {
    DebugRelay::run([&](DebugRelay& relay) {
        relay.pending.push_back(std::move(ping));
        throw Disconnected{ERROR_BROKEN_PIPE};
    },revoke);
}
#endif

// The profile follows the logical database, never its current location.
static std::string logicalDatabase(const std::string& value) {
    auto hash=[](const std::string& s) {
        return s.size()==64 && s.find_first_not_of("0123456789abcdef")==std::string::npos;
    };
    if(hash(value)) return value;
    if(value.size()!=136 || (value.compare(0,7,"v2:bsp:") && value.compare(0,7,"v2:own:")) ||
       value[71]!=':' || !hash(value.substr(7,64)) || !hash(value.substr(72))) return {};
    return value.substr(7,64);
}

bool DvcTransport::Start(std::string channel,std::string database,std::string user,std::string details) {
    std::lock_guard<std::mutex> guard(lifecycle_);
    if(worker_.joinable() || channel.empty() || channel.size()>64 ||
       channel.find_first_not_of("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-")!=std::string::npos ||
       logicalDatabase(database).empty() ||
       !validUuid(user)) return false;
    stop_=false;
    closed_=false;
    try { worker_=std::thread(&DvcTransport::Run,this,channel,database,user,details); }
    catch(...) { return false; }
    return true;
}

bool DvcTransport::Stop() {
    std::lock_guard<std::mutex> guard(lifecycle_);
    CloseQueue();
    if(worker_.joinable()) worker_.join();
    std::lock_guard<std::mutex> lock(mutex_);
    status_.clear();
    journal_.clear();
    journalStream_.clear();
    journalAck_.clear();
    id_.clear();
    job_.clear();
    response_.clear();
    phase_=Phase::None;
    notifyApproval_=notifyRunning_=invalidate_=false;
    shortAllowed_=shortQueued_=false;
    return closed_;
}

void DvcTransport::CloseQueue() {
    // Serialize with Reply. Do not hold this mutex across a join or save.
    std::lock_guard<std::mutex> lock(mutex_);
    stop_=true;
}

std::string DvcTransport::TakeReply(bool disconnected,bool& shortened) {
    std::lock_guard<std::mutex> lock(mutex_);
    Expire(disconnected);
    shortened=std::exchange(shortQueued_,false);
    return std::exchange(response_,{});
}

void DvcTransport::Status(const std::string& value) {
    std::lock_guard<std::mutex> lock(mutex_);
    status_=":"+value;
}

std::string DvcTransport::Next() {
    std::lock_guard<std::mutex> lock(mutex_);
    if(std::exchange(invalidate_,false)) return ":permissions_reset";
    if(stop_) return std::exchange(status_,{});
    Expire(false);
    // A replacement client needs proof of registration before its first job.
    // Never leave an old ready event behind that job.
    if(status_==":ready") return std::exchange(status_,{});
    if(phase_==Phase::ExitSaved) {
        phase_=Phase::ExitTaken;
        return ":exit_saved:"+id_;
    }
    if(!job_.empty()) {
        if(GetTickCount64()<deadline_) return std::exchange(job_,{});
        job_.clear();
        response_=Json{{"success",false},{"id",id_},{"error","timeout"}}.dump();
    }
    if(status_.empty() && !journal_.empty()) return std::exchange(journal_,{});
    return std::exchange(status_,{});
}

ReplyStatus DvcTransport::Reply(const std::string& id,std::string body,const std::string& outcome) {
    std::lock_guard<std::mutex> lock(mutex_);
    if(stop_ || id.empty() || id_!=id || !job_.empty() || !response_.empty() || body.empty() ||
       (phase_!=Phase::None && phase_!=Phase::Offered && phase_!=Phase::Awaiting && phase_!=Phase::Running))
        return ReplyStatus::Unavailable;
    const auto status=limitReply(id,body,shortAllowed_,outcome);
    shortQueued_=status==ReplyStatus::Short;
    response_=std::move(body);
    phase_=phase_==Phase::Running ? Phase::Replied : Phase::Finished;
    return status;
}

// Linearize start with expiry and disconnect. Only a command which the
// current form already took from the queue can advance to running.
bool DvcTransport::Mark(const std::string& id,const std::string& state) {
    std::lock_guard<std::mutex> lock(mutex_);
    if(!stop_ && !journalStream_.empty() && id==journalStream_ && state.rfind("journal:",0)==0) {
        auto seq=state.substr(8);
        if(seq.empty() || seq.size()>16 || seq.find_first_not_of("0123456789")!=std::string::npos) return false;
        journalAck_=seq;
        return true;
    }
    if(stop_ || id.empty() || id!=id_ || !job_.empty() || !response_.empty() || GetTickCount64()>=deadline_) return false;
    if(state=="commit_exit" && phase_==Phase::ExitTaken) {
        phase_=Phase::ExitCommitted;
        return true;
    }
    if(phase_!=Phase::Offered && phase_!=Phase::Awaiting) return false;
    if(state=="current") return phase_==Phase::Awaiting;
    if(state=="awaiting_approval" && phase_==Phase::Offered) {
        phase_=Phase::Awaiting;
        notifyApproval_=true;
    } else if(state=="running") {
        phase_=Phase::Running;
        notifyRunning_=true;
    } else return false;
    return true;
}

void DvcTransport::Expire(bool disconnected) {
    if(disconnected) {
        journal_.clear();
        journalStream_.clear();
        journalAck_.clear();
        invalidate_=true;
        if(status_==":ready") status_.clear();
        if(phase_==Phase::Replied) phase_=Phase::Finished;
    }
    if(!disconnected && GetTickCount64()<deadline_) return;
    if(phase_==Phase::ExitSaved || phase_==Phase::ExitTaken) {
        phase_=Phase::Finished;
        return;
    }
    if(phase_!=Phase::Offered && phase_!=Phase::Awaiting) return;
    phase_=Phase::Finished;
    job_.clear();
    response_=Json{{"success",false},{"id",id_},{"error","approval_stale"},
                   {"lifecycle_outcome","rejected"},{"rejection_reason","approval_stale"}}.dump();
}

// Synced follows the matching durable ACK. Do not send Ready while the form
// is deciding whether to leave, even after it takes the one-shot notification.
// The worker keeps servicing the wire, so a disconnect can revoke the grant.
bool DvcTransport::HoldReady(const std::string& savedExit) {
    std::lock_guard<std::mutex> lock(mutex_);
    if(stop_ || phase_==Phase::ExitCommitted) return true;
    if(!savedExit.empty() && id_==savedExit && GetTickCount64()<deadline_) {
        if(phase_==Phase::Replied) phase_=Phase::ExitSaved;
        if(phase_==Phase::ExitSaved || phase_==Phase::ExitTaken) return true;
    }
    id_.clear();
    phase_=Phase::None;
    return false;
}

namespace {
// Extract the validated job without converting numeric arguments to doubles.
// No other top-level field in REQUEST can contain a nested object.
std::string jobText(const std::string& raw) {
    bool quoted=false;
    size_t start=0;
    int depth=0;
    for(size_t i=0;i<raw.size();++i) {
        char c=raw[i];
        if(quoted && c=='\\') { ++i; continue; }
        if(c=='"') quoted=!quoted;
        if(quoted) continue;
        if(c=='{' && ++depth==2) start=i;
        if(c=='}' && --depth==1) return raw.substr(start,i-start+1);
    }
    throw Rejected{"invalid_job"};
}

Json requestKey(const Json& m,const std::string& generation,const Json& tools) {
    const auto& job=m.at("job");
    std::string fp=m.at("fp");
    check(m.size()==7 && validUuid(m.at("operation_id")) && validUuid(m.at("delivery_id")) &&
          m.at("origin")==generation && fp.size()==64 && fp.find_first_not_of("0123456789abcdef")==std::string::npos &&
          m.at("start_ms").is_number_unsigned() && m.at("start_ms")>0 && m.at("start_ms")<=180000 &&
          job.is_object() && job.size()==5 && job.at("id")==m.at("operation_id") &&
          job.at("params").is_object() && job.at("lifecycle_version")==1 && job.at("lifecycle_progress_version")==1 &&
          std::find(tools.begin(),tools.end(),job.at("tool"))!=tools.end(),"invalid_job");
    return {{"operation_id",m.at("operation_id")},{"delivery_id",m.at("delivery_id")},
            {"origin",generation},{"fp",fp}};
}

const Json limits={{"fragment",fragment},{"control",fragment},{"credit",1},{"request",maxRequest},{"result",maxResult}};
}

void DvcTransport::Run(std::string channel,std::string database,std::string user,std::string details) {
    try {
        Json report;
        if(!details.empty() && details.size()<=3072)
            report=Json::parse(details,nullptr,false);
        const bool extended=takeFormFlag(report,"form_reads_v1");
        const bool direct=takeFormFlag(report,"direct_code_v1");
        const auto controls=takeControls(report);
        const auto diagnostics=takeDiagnostics(report);
        const auto endpoint=takeDebugEndpoint(report);
        const bool journal=takeFormFlag(report,"debug_journal_v1") && endpoint.is_object();
        auto offered=Features::offer(report.is_object(),extended,direct,controls,endpoint.is_object());
        if(journal) offered.push_back("debug_journal_v1");
        auto offeredTools=withControls(extended?formTools:allowedTools,controls);
        if(extended) for(const auto& name:diagnostics) {
            offered.push_back("diag_"+name.get<std::string>());
            offeredTools.push_back(name);
        }
        // Only a supporting form can confirm a second Hello. Never forward
        // the one-time proof with monitor details or store it in the profile.
        std::string form,proof;
        if(report.is_object() && report.contains("rebind_v1")) {
            form=report.at("rebind_v1").get<std::string>();
            proof=report.value("rebind_proof",std::string{});
            report.erase("rebind_v1");
            report.erase("rebind_proof");
            check(validUuid(form) && (proof.empty() || validUuid(proof)));
            offered.push_back("rebind_v1");
        }
        const auto subject=principal(logicalDatabase(database),user);
        // A form keeps its identity across HTTP/file/DVC. A fresh attempt
        // and session are still required on every new transport.
        const auto instance=!form.empty()?form:endpoint.contains("instance")?endpoint.at("instance").get<std::string>():uuid();
        const auto session=uuid();
        Record record("binding/"+subject+"/"+channel);
        auto& state=record.data;
        if(state.is_null()) {
            state={{"binding_id",uuid()},{"proxy_id",""}};
            record.save();
        }
        const std::string binding=state.at("binding_id");
        check(validUuid(binding) && validUuid(subject),"invalid_profile");
        MissingResult missing(state);

        // Persist independently of the link. A late reply can arrive while offline.
        auto collect=[&](bool disconnected=false) {
            bool shortened;
            auto body=TakeReply(disconnected,shortened);
            if(!body.empty()) persistReply(record,std::move(body),shortened);
        };

        RunAndDrain([&] {
        unsigned retry=250;
        while(!stop_) {
            try {
                Channel link(stop_);
                Wire wire;
                DebugRelay::run([&](DebugRelay& relay) {
                std::string generation,attempt=uuid();
                bool ready=false, synced=false, waiting=false, awaitingAck=false, awaitingReview=false;
                bool debugReady=false;
                std::string exitAction,savedExit;
                Features features;
                Json receipt,gen,tools;
                auto send=[&](Kind kind,const Json& data) { wire.send(link,kind,data.dump()); };
                Json hello={{"minor",0},{"caps",offered},{"required",capabilities},{"tools",offeredTools},
                            {"limits",limits},{"binding_id",binding},{"principal_id",subject},{"database_id",database},
                            {"channel",channel},{"session",session},{"instance",instance},{"attempt",attempt},
                            {"resume",state.at("proxy_id")!=""}};
                if(!proof.empty() && state.at("proxy_id")=="" && !state.contains("pending"))
                    hello["rebind"]=proof;
                send(Hello,hello);
                auto opened=GetTickCount64();
                while(!stop_) {
                    collect();
                    relay.flush(wire,link);
                    if(debugReady && features.debugJournal) {
                        std::string ack,stream;
                        {
                            std::lock_guard<std::mutex> lock(mutex_);
                            ack=std::exchange(journalAck_,{});
                            stream=journalStream_;
                        }
                        if(!ack.empty()) send(DebugResponse,Json{{"generation",generation},
                            {"journal_stream",stream},{"journal_ack",std::stoll(ack)}});
                    }
                    if(synced && !HoldReady(savedExit)) {
                        savedExit.clear();
                        send(Ready,gen);
                        synced=false;
                        ready=true;
                        // Synced is a pulse. Debugging must remain available while
                        // the form is busy in a BSL breakpoint and has no credit.
                        debugReady=features.debugRelay;
                        Status("ready");
                    }
                    if(waiting) {
                        bool approval,running;
                        {
                            std::lock_guard<std::mutex> lock(mutex_);
                            approval=std::exchange(notifyApproval_,false);
                            running=std::exchange(notifyRunning_,false);
                        }
                        auto notify=[&](const char* value) {
                            auto event=state.at("pending");
                            event["generation"]=generation;
                            event["state"]=value;
                            send(State,event);
                        };
                        if(approval) notify("awaiting_approval");
                        if(running) notify("running");
                    }
                    if(waiting && hasReply(state)) {
                        const auto& body=storedReply(state,features.shortResult);
                        receipt=state.at("pending");
                        receipt["generation"]=generation;
                        receipt["digest"]=sha(body);
                        auto raw=receipt.dump();
                        raw.pop_back();
                        wire.send(link,Result,raw+",\"body\":"+body+"}");
                        waiting=false;
                        awaitingAck=true;
                    }

                    unsigned char kind;
                    std::string raw;
                    if(!wire.next(kind,raw)) {
                        auto now=GetTickCount64();
                        if((generation.empty() && now-opened>10000) || now-wire.last>35000 ||
                           (wire.began && (now-wire.began>30000 || now-wire.last>5000)))
                            throw Disconnected{ERROR_TIMEOUT};
                        if(link.receive(wire.stream,waiting?10:50)) wire.last=GetTickCount64();
                        continue;
                    }
                    auto m=parse(raw);
                    if(kind==Error) {
                        auto code=m.at("code").get<std::string>();
                        check(!code.empty() && code.size()<=64 &&
                              code.find_first_not_of("abcdefghijklmnopqrstuvwxyz_")==std::string::npos);
                        CloseQueue();
                        if(!form.empty() && proof.empty() && generation.empty() && code=="access_denied" && m.contains("rebind")) {
                            const auto nonce=m.at("rebind").get<std::string>();
                            check(validUuid(nonce));
                            Status("rebind:"+attempt.substr(0,8)+":"+nonce);
                            return;
                        }
                        Status(code);
                        return;
                    }
                    if(generation.empty()) {
                        check(kind==Welcome && m.size()==9 && m.at("binding_id")==binding && m.at("attempt")==attempt &&
                              m.at("minor")==0 && m.at("limits")==limits &&
                              m.at("required")==capabilities);
                        features=Features::select(m.at("caps"),report.is_object(),extended,direct,controls,endpoint.is_object(),journal,diagnostics);
                        wire.debugRelay=features.debugRelay;
                        check(features.acceptsTools(m.at("tools")));
                        missing.welcome(features.recovery);
                        if(state.contains("short_body") && !features.shortResult) throw Rejected{"reconciliation_required"};
                        tools=m.at("tools");
                        generation=m.at("generation");
                        check(validUuid(generation) && validUuid(m.at("proxy_id")));
                        if(state.at("proxy_id")=="") {
                            state["proxy_id"]=m.at("proxy_id");
                            record.save();
                        }
                        check(m.at("proxy_id")==state.at("proxy_id"),"profile_mismatch");
                        gen={{"generation",generation}};
                        Json bound={{"binding_id",binding},{"proxy_id",state.at("proxy_id")},{"generation",generation}};
                        if(state.contains("pending")) bound["pending"]=state.at("pending");
                        features.addDetails(bound,report);
                        if(features.debugRelay) bound["debug"]=endpoint;
                        send(Bound,bound);
                        retry=250;
                        continue;
                    }
                    check(m.at("generation")==generation);
                    switch(kind) {
                    case DebugRequest:
                        check(debugReady);
                        if(features.debugJournal && m.contains("journal")) {
                            const auto& batch=m.at("journal");
                            check(m.size()==2 && validUuid(batch.at("stream")) && batch.at("events").is_array()
                                && batch.at("events").size()<=16 && raw.size()<=8192);
                            std::lock_guard<std::mutex> lock(mutex_);
                            journalStream_=batch.at("stream").get<std::string>();
                            journal_=":journal:"+batch.dump();
                            break;
                        }
                        relay.submit(endpoint.at("port").get<int>(),std::move(m),features.debugAlias);
                        break;
                    case Ping:
                        check(m.size()==2 && validUuid(m.at("nonce")));
                        send(Pong,m);
                        break;
                    case Synced:
                        check(m==gen && !ready && !synced && !state.contains("pending"));
                        synced=true;
                        break;
                    case Request: {
                        check(ready && !state.contains("pending"));
                        auto key=requestKey(m,generation,tools);
                        const auto& tool=m.at("job").at("tool");
                        const bool code=tool=="execute_code";
                        validateControl(tool,m.at("job").at("params"));
                        exitAction=isExit(tool)?tool.get<std::string>():"";
                        if(code) {
                            const auto& args=m.at("job").at("params");
                            check(args.size()==2 && args.at("code").is_string() &&
                                  !args.at("code").get_ref<const std::string&>().empty() &&
                                  (args.at("execution_context")=="server" || args.at("execution_context")=="client"),"invalid_job");
                        }
                        check(key.at("operation_id")!=state.value("last",""),"reconciliation_required");
                        ready=false;
                        waiting=true;
                        auto deadline=GetTickCount64()+m.at("start_ms").get<unsigned>();
                        state["pending"]=key;
                        record.save();
                        std::lock_guard<std::mutex> lock(mutex_);
                        deadline_=deadline;
                        // Pin the capability to the issued job, even if the
                        // form returns while the connection is being replaced.
                        shortAllowed_=features.shortResult;
                        phase_=(code || tool=="set_approval_mode" || !exitAction.empty())?Phase::Offered:Phase::None;
                        id_=key.at("operation_id");
                        job_=jobText(raw);
                        break;
                    }
                    case Resume: {
                        check(!ready && !waiting && !awaitingAck && !awaitingReview && state.contains("pending"),
                              "reconciliation_required");
                        if(missing.resume(state,generation,m)) {
                            m["state"]="result_missing";
                            send(State,m);
                            awaitingReview=true;
                            Status("result_missing");
                        } else waiting=true;
                        break;
                    }
                    case Reconciled: {
                        check(awaitingReview,"reconciliation_required");
                        missing.reconcile(record,m);
                        awaitingReview=false;
                        break;
                    }
                    case Ack: {
                        check(awaitingAck,"reconciliation_required");
                        savedExit=persistAck(record,receipt,m,exitAction);
                        exitAction.clear();
                        awaitingAck=false;
                        break;
                    }
                    case Close:
                        check(m==gen);
                        {
                            std::lock_guard<std::mutex> lock(mutex_);
                            Expire(true);
                        }
                        send(Closed,gen);
                        throw Disconnected{ERROR_BROKEN_PIPE};
                    default: throw Rejected{"protocol_error"};
                    }
                }
                if(!generation.empty() && !waiting && !awaitingAck && !state.contains("pending"))
                    closed_=closeSession(link,wire,gen,features.closeAck);
                },[&]{collect(true);});
            } catch(const Disconnected& d) {
                {
                    std::lock_guard<std::mutex> lock(mutex_);
                    // A consumed grant is terminal, even if the form has not
                    // yet called Stop. Never attach a replacement generation.
                    if(phase_==Phase::ExitCommitted) return;
                }
                Status("disconnected_"+std::to_string(d.error));
                for(unsigned elapsed=0;elapsed<retry && !stop_;elapsed+=50) {
                    collect();
                    Sleep(50);
                }
                retry=std::min(5000u,retry*2);
            }
        }
        },collect);
    } catch(const Rejected& e) { CloseQueue(); Status(e.reason); }
      catch(...) { CloseQueue(); Status("protocol_error"); }
}
}
