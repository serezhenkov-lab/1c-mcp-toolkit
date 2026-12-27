#include "dvc_result.h"
#include "dvc.h"
#include <iostream>

using namespace mcp::dvc;

template<class F> void reject(F attempt) {
    try { attempt(); }
    catch(const Rejected&) { return; }
    throw std::runtime_error("invalid response accepted");
}

static void negotiation() {
    Json reportFields={{"form_reads_v1",true},{"build","26.D26.P06"}};
    check(takeFormFlag(reportFields,"form_reads_v1") && reportFields.size()==1 && !takeFormFlag(reportFields,"form_reads_v1"));
    reportFields["form_reads_v1"]="true";
    check(!takeFormFlag(reportFields,"form_reads_v1"));
    reportFields["direct_code_v1"]=true;
    check(takeFormFlag(reportFields,"direct_code_v1") && reportFields.size()==1);
    auto codeCaps=capabilities;
    codeCaps.push_back("direct_code_v1");
    check(Features::offer(true,false,true).back()=="direct_code_v1");
    reject([&]{Features::select(codeCaps,true,true,false);});
    auto codeOnly=Features::select(codeCaps,true,false,true);
    check(codeOnly.directCode && !codeOnly.acceptsTools(readTools) && codeOnly.acceptsTools(allowedTools));
    check(!Features::select(capabilities,true,true,true).directCode);
    auto upgraded=capabilities;
    upgraded.push_back("form_reads_v1");
    check(Features::offer(true,true).back()=="form_reads_v1");
    reject([&]{Features::select(upgraded,true,false);});
    auto oldProxy=Features::select(capabilities,true,true);
    check(oldProxy.acceptsTools(allowedTools) && oldProxy.acceptsTools(readTools) && !oldProxy.acceptsTools(formTools));
    auto current=Features::select(upgraded,true,true);
    auto combined=upgraded;
    combined.push_back("direct_code_v1");
    check(Features::select(combined,true,true,true).acceptsTools(formTools));
    check(current.acceptsTools(formTools) && !current.acceptsTools(allowedTools));
    auto changed=formTools;
    changed.back()="catalog_probe";
    check(!current.acceptsTools(changed));
    changed=formTools;
    changed.push_back("close_1c_session");
    check(!current.acceptsTools(changed));
    for(bool report:{false,true}) {
        auto offered=Features::offer(report);
        check(offered.back()=="recovery_v1" && offered[offered.size()-2]=="short_result_v1");
        for(const auto* details:{"","monitor_details","status_version_v1"}) {
            for(bool close:{false,true}) for(bool shortened:{false,true}) for(bool recover:{false,true}) {
                auto caps=capabilities;
                if(*details) caps.push_back(details);
                if(close) caps.push_back("close_ack");
                if(shortened) caps.push_back("short_result_v1");
                if(recover) caps.push_back("recovery_v1");
                if(!report && *details) {
                    reject([&]{Features::select(caps,report);});
                    continue;
                }
                auto features=Features::select(caps,report);
                check(features.closeAck==close && features.shortResult==shortened && features.recovery==recover);
                Json raw={{"build","v1"},{"platform_version","8.3"},{"release","1.0"},
                          {"base","test"},{"client_host","pc"},{"client_ips",{"localhost"}}};
                Json bound=Json::object();
                features.addDetails(bound,raw);
                if(!*details) check(!bound.contains("details"));
                else if(std::string(details)=="monitor_details") check(bound.at("details")==raw);
                else check(bound.at("details")==Json{{"build","v1"},{"platform_version","8.3"},
                                                       {"release","1.0"},{"details_version",1}});
            }
        }
    }
    reject([]{Features::select(Features::offer(true),true);}); // cannot select both levels of access
    auto caps=Features::offer(false);
    caps.push_back("short_result_v1");
    reject([&]{Features::select(caps,false);});
    reject([]{Features::select({"short_result_v1"},false);});
}

static void boundaries() {
    const auto id=uuid();
    auto original=Json{{"id",id},{"success",true},{"data","<xml>&"}}.dump();
    for(unsigned size:{maxResult-1,maxResult,maxResult+1}) for(bool agreed:{false,true}) {
        auto body=original;
        body.insert(body.find("<xml>"),size-body.size(),'&');
        const auto before=body;
        auto status=limitReply(id,body,agreed,"succeeded");
        if(size<=maxResult) check(status==ReplyStatus::Full && before==body);
        else {
            Json expected={{"id",id},{"success",false},{"error","message_too_large"}};
            if(agreed) {
                expected["result_available"]=false;
                expected["execution_outcome"]="succeeded";
            }
            check(status==(agreed?ReplyStatus::Short:ReplyStatus::LegacyLimit) && parse(body)==expected);
        }
    }
    for(const auto* code:{"","failed","unknown","unexpected","user_declined","approval_stale","mode_deny"}) {
        std::string body(maxResult+1,'x');
        auto status=limitReply(id,body,true,code);
        auto value=parse(body);
        check(value.at("id")==id && value.at("success")==false && value.at("error")=="message_too_large");
        if(!*code) {
            check(status==ReplyStatus::LegacyLimit && value.size()==3);
            continue;
        }
        check(status==ReplyStatus::Short && value.at("result_available")==false);
        const std::string outcome=code;
        if(outcome=="mode_deny" || outcome=="user_declined" || outcome=="approval_stale")
            check(value.at("execution_outcome")=="rejected" && value.at("rejection_reason")==outcome);
        else check(value.at("execution_outcome")==(outcome=="failed"?"failed":"unknown"));
    }
}

static void recovery() {
    const auto id=uuid();
    Json key={{"operation_id",id},{"delivery_id",uuid()},{"origin",uuid()},{"fp",sha("command")}};
    std::string body(maxResult+1,'x');
    check(limitReply(id,body,true,"succeeded")==ReplyStatus::Short);
    Json state={{"pending",key},{"short_body",body}};
    Json receipt=key;
    receipt["generation"]=key["origin"];
    receipt["digest"]=sha(body);
    // Restore the same record after losing the first ACK.
    auto restored=parse(state.dump());
    check(hasReply(restored) && !restored.contains("body") && storedReply(restored,true)==body);
    reject([&]{storedReply(restored,false);});
    auto current=receipt;
    current["generation"]=uuid();
    reject([&]{acknowledge(restored,current,receipt);});
    auto conflict=current;
    conflict["digest"]=sha("other");
    reject([&]{acknowledge(restored,current,conflict);});
    check(restored==state && sha(storedReply(restored,true))==current.at("digest"));
    acknowledge(restored,current,current);
    check(!hasReply(restored) && !restored.contains("pending") && restored.at("last")==id);
    Json old={{"pending",key},{"body","legacy"}};
    check(storedReply(old,true)=="legacy" && storedReply(old,false)=="legacy");
}

struct Profile {
    Json data,disk;
    bool writeError=false;
    void save() {
        check(!writeError,"storage_unavailable");
        disk=data;
    }
};

struct Link {
    std::string bytes;
    void write(const char* p,size_t n,ULONGLONG) { bytes.append(p,n); }
};

static void missingResult() {
    static_assert(Reconciled==17);
    Json key={{"operation_id",uuid()},{"delivery_id",uuid()},{"origin",uuid()},{"fp",sha("job")}};
    Json state={{"proxy_id",uuid()},{"binding_id",uuid()},{"pending",key}};
    Json resume=key;
    const auto generation=uuid();
    resume["generation"]=generation;
    Profile store{state,state};
    // A pipe reconnect in the original worker does not imply a lost result.
    MissingResult warm(Json::object());
    warm.welcome(true);
    check(!warm.resume(state,generation,resume));
    reject([&]{warm.reconcile(store,resume);});
    for(const auto* field:{"body","short_body"}) {
        auto delivered=state;
        delivered[field]="saved";
        MissingResult replay(delivered);
        replay.welcome(true);
        check(!replay.resume(delivered,generation,resume));
        reject([&]{replay.reconcile(store,resume);});
    }
    auto invalid=state;
    invalid["pending"]["fp"]="broken";
    reject([&]{MissingResult corrupt(invalid);});
    MissingResult cold(state);
    reject([&]{cold.welcome(false);});
    cold.welcome(true);
    reject([&]{cold.reconcile(store,resume);});
    reject([&]{cold.resume(state,uuid(),resume);});
    check(cold.resume(state,generation,resume));
    reject([&]{cold.resume(state,generation,resume);});
    for(const auto* field:{"operation_id","delivery_id","origin","fp","generation","extra"}) {
        auto wrong=resume;
        wrong[field]=uuid();
        reject([&]{cold.reconcile(store,wrong);});
    }
    // Dropping the connection invalidates even an exact previous confirmation.
    cold.welcome(true);
    reject([&]{cold.reconcile(store,resume);});
    const auto next=uuid();
    const auto previous=resume;
    resume["generation"]=next;
    check(cold.resume(state,next,resume));
    reject([&]{cold.reconcile(store,previous);});
    store.data["body"]="late";
    reject([&]{cold.reconcile(store,resume);});
    store.data=state;
    store.writeError=true;
    reject([&]{cold.reconcile(store,resume);});
    check(store.disk==state && store.data==state);

    Wire sender,reader;
    Link link;
    sender.send(link,Reconciled,resume.dump());
    reader.stream=link.bytes;
    unsigned char type;
    std::string raw;
    check(reader.next(type,raw) && type==Reconciled && parse(raw)==resume);
    Wire unsupported;
    unsupported.stream=link.bytes;
    unsupported.stream[5]=18;
    reject([&]{unsupported.next(type,raw);});

    // After a failed durable write the next worker repeats only the review.
    MissingResult restarted(store.disk);
    restarted.welcome(true);
    check(restarted.resume(store.disk,next,resume));
    store.writeError=false;
    restarted.reconcile(store,parse(raw));
    state.erase("pending");
    state["last"]=key.at("operation_id");
    check(store.disk==state && store.data==state && !hasReply(store.disk));
    reject([&]{restarted.reconcile(store,resume);});
    restarted.welcome(false);
    // A later job in this worker must still be treated as live.
    state["pending"]=key;
    check(!restarted.resume(state,next,resume));
}

#ifdef MCPHTTPTRANSPORT_DVC_TEST
namespace mcp {
// Inject only the worker boundary. This uses the real queue and persistence
// checks with an in-memory profile. No WTS channel or user profile is opened.
struct DvcQueueTest {
    static void run() {
        const auto id=uuid();
        const Json pending={{"pending",{{"operation_id",id}}}};
        const auto reply=Json{{"id",id},{"success",true}}.dump();
        for(bool shortBody:{false,true}) for(bool rejected:{false,true}) {
            Profile profile{pending,pending};
            DvcTransport t;
            t.id_=id;
            t.phase_=DvcTransport::Phase::Running;
            t.shortAllowed_=true;
            auto collect=[&](bool disconnected) {
                bool shortened;
                auto body=t.TakeReply(disconnected,shortened);
                if(!body.empty()) persistReply(profile,std::move(body),shortened);
            };
            try {
                t.RunAndDrain([&]{
                    // A temporary disconnect allows a late result from the form.
                    collect(true);
                    auto status=t.Reply(id,shortBody?std::string(maxResult+1,'x'):reply,"succeeded");
                    check(status==(shortBody?ReplyStatus::Short:ReplyStatus::Full));
                    if(rejected) throw Rejected{"access_denied"};
                    t.CloseQueue();
                    t.Status("channel_busy");
                },collect);
                check(!rejected);
                check(t.Next()==":permissions_reset" && t.Next()==":channel_busy");
            } catch(const Rejected& e) {
                check(rejected && std::string(e.reason)=="access_denied");
            }
            check(t.stop_ && hasReply(profile.disk) && profile.disk.contains("pending"));
            auto restored=storedReply(profile.disk,true);
            if(shortBody) check(parse(restored).at("execution_outcome")=="succeeded");
            else check(restored==reply);
            check(t.Reply(id,reply)==ReplyStatus::Unavailable);
        }
        // A writer arriving after the final drain must not receive Full.
        DvcTransport ended;
        ended.id_=id;
        ended.phase_=DvcTransport::Phase::Running;
        ended.RunAndDrain([]{},[&](bool disconnect){
            bool shortened;
            check(ended.TakeReply(disconnect,shortened).empty());
            check(ended.Reply(id,reply)==ReplyStatus::Unavailable);
        });
        DvcTransport closing;
        closing.id_=id;
        auto result=closing.Reply(id,reply);
        check(result==ReplyStatus::Full);
        Profile profile{pending,pending};
        closing.worker_=std::thread([&]{
            closing.RunAndDrain([&]{while(!closing.stop_) std::this_thread::yield();},[&](bool disconnected){
                bool shortened;
                auto body=closing.TakeReply(disconnected,shortened);
                persistReply(profile,std::move(body),shortened);
            });
        });
        closing.Stop();
        check(storedReply(profile.disk,true)==reply);
        DvcTransport failed;
        failed.id_=id;
        profile={pending,pending,true};
        try {
            failed.RunAndDrain([&]{check(failed.Reply(id,reply)==ReplyStatus::Full);},[&](bool disconnected){
                bool shortened;
                auto body=failed.TakeReply(disconnected,shortened);
                persistReply(profile,std::move(body),shortened);
            });
            check(false);
        } catch(const Rejected& e) {
            check(std::string(e.reason)=="storage_unavailable" && !hasReply(profile.disk));
        }
    }
};
}
#endif

int main() {
    negotiation();
    boundaries();
    recovery();
    missingResult();
#ifdef MCPHTTPTRANSPORT_DVC_TEST
    mcp::DvcQueueTest::run();
    std::cout<<"DVC reply queue closure and final drain OK\n";
#endif
    std::cout<<"DVC negotiation, limits, receipt replay and missing result recovery OK\n";
}
