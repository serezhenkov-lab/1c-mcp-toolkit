#include "dvc_result.h"
#include "dvc_debug_ui.h"
#include "dvc.h"
#include "dbgs_limits.h"
#include "debug_journal_time.h"
#include <functional>
#include <future>
#include <iostream>

using namespace mcp::dvc;

template<class F> void reject(F attempt) {
    try { attempt(); }
    catch(const Rejected&) { return; }
    throw std::runtime_error("invalid response accepted");
}

static void debugJournalTimeBoundary() {
    std::tm local{};
    local.tm_year = 2026 - 1900;
    local.tm_mon = 11;
    local.tm_mday = 31;
    local.tm_hour = 15;
    local.tm_min = 45;
    local.tm_sec = 49;
    local.tm_isdst = -1;
    const std::int64_t start = std::mktime(&local) * 1000LL + 999;
    check(mcp::DebugJournalTime(start) == "20261231154549");
    check(mcp::DebugJournalTime(start + 1) == "20261231154550");
    check(mcp::DebugJournalTime(start + 69) == "20261231154550");
}

static void debugCleanup() {
    DebugUI ui;
    const auto id=uuid();
    const auto body="<request><infoBaseAlias>DefAlias</infoBaseAlias><idOfDebuggerUI>"+id+"</idOfDebuggerUI>";
    Json attach={{"cmd","attachDebugUI"},{"body",body+"<options><foregroundAbility>true</foregroundAbility></options></request>"}};
    Json ok={{"status",200},{"body","<result>registered</result>"}};
    ui.observed(attach,{{"status",200},{"body","<result>ibInDebug</result>"}});
    check(ui.cleanup().is_null());
    ui.observed(attach,ok);
    check(ui.cleanup().at("cmd")=="detachDebugUI" && ui.cleanup().at("body")==body+"</request>");
    auto other=body;
    other.replace(other.find(id),id.size(),uuid());
    ui.observed({{"cmd","detachDebugUI"},{"body",other+"</request>"}},ok);
    check(!ui.cleanup().is_null());
    const auto measure=body+"<measureModeSeanceID>"+uuid()+"</measureModeSeanceID></request>";
    ui.observed({{"cmd","setMeasureMode"},{"body",measure},{"retain",true}},ok);
    check(ui.cleanup().is_null());
    ui.observed({{"cmd","setMeasureMode"},{"body",body+"<measureModeSeanceID>00000000-0000-0000-0000-000000000000</measureModeSeanceID></request>"}},ok);
    check(!ui.cleanup().is_null());
    ui.observed({{"cmd","detachDebugUI"},{"body",body+"</request>"}},ok);
    check(ui.cleanup().is_null());
}

static void debugAliasCleanup() {
    // The actual wire envelope emitted by dbgsSession.request in GoProxy.
    const std::string header=R"(<?xml version="1.0" encoding="UTF-8"?><request xmlns="http://v8.1c.ru/8.3/debugger/debugRDBGRequestResponse" xmlns:bd="http://v8.1c.ru/8.3/debugger/debugBaseData" xmlns:calc="http://v8.1c.ru/8.3/debugger/debugCalculations" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">)";
    const std::string options="<options><foregroundAbility>true</foregroundAbility></options></request>";
    const auto id=uuid();
    const std::string ref=u8"\u0422\u0435\u0441\u0442 1.2_A-B";
    auto request=[&](const std::string& alias,const std::string& token) {
        return header+"<infoBaseAlias>"+alias+"</infoBaseAlias><idOfDebuggerUI>"+token+"</idOfDebuggerUI>";
    };
    const auto body=request(ref,id);
    const Json ok={{"status",200},{"body","<response><result>registered</result></response>"}};
    auto attach=[&](const std::string& prefix){return Json{{"cmd","attachDebugUI"},{"body",prefix+options}};};
    DebugUI ui;
    check(DebugUI::canAttach(attach(request("DefAlias",id)),false));
    check(!DebugUI::canAttach(attach(body),false) && DebugUI::canAttach(attach(body),true));
    ui.observed(attach(body),ok);
    check(ui.cleanup().is_null());
    for(const auto& bad:std::vector<std::string>{
        "",".ref","-ref","ref ","ref\n","ref<other>","x&amp;y","name\"","_x/","x</infoBaseAlias><infoBaseAlias>y",
        std::string(129,'x'),std::string("A\0B",3),std::string("\xc0\xaf",2)}) {
        auto m=attach(request(bad,id));
        check(!DebugUI::canAttach(m,true));
        ui.observed(m,ok,true);
        check(ui.cleanup().is_null());
    }
    for(const auto& bad:{request(ref,"00000000-0000-0000-0000-000000000000"),
        request(ref,id+"</idOfDebuggerUI><idOfDebuggerUI>"+uuid()),"junk"+body,body+"<extra/>"}) {
        check(!DebugUI::canAttach(attach(bad),true));
    }
    ui.observed(attach(body),ok,true);
    const auto cleanup=ui.cleanup();
    check(cleanup.at("cmd")=="detachDebugUI" && cleanup.at("body")==body+"</request>");
    for(const auto& wrong:{request("Other",id),request(ref,uuid())}) {
        ui.observed(attach(wrong),ok,true);
        ui.observed({{"cmd","detachDebugUI"},{"body",wrong+"</request>"}},ok,true);
        ui.observed({{"cmd","setMeasureMode"},{"body",wrong+"<measureModeSeanceID>"+uuid()+"</measureModeSeanceID></request>"},{"retain",true}},ok,true);
        check(ui.cleanup()==cleanup);
    }
    ui.observed(cleanup,ok,true);
    check(ui.cleanup().is_null());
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
    Json flags={{"diag_inspect_form",true},{"diag_analyze_query",false}};
    auto offeredDiagnostics=takeDiagnostics(flags);
    check(flags.empty() && offeredDiagnostics==Json::array({"inspect_form"}));
    auto diagnosticCaps=upgraded;
    diagnosticCaps.push_back("diag_inspect_form");
    reject([&]{Features::select(diagnosticCaps,true,true);});
    auto selectedDiagnostics=Features::select(diagnosticCaps,true,true,false,Json::array(),false,false,offeredDiagnostics);
    check(selectedDiagnostics.acceptsTools(withControls(formTools,offeredDiagnostics)));
    check(!selectedDiagnostics.acceptsTools(formTools));
    check(!current.acceptsTools(withControls(formTools,offeredDiagnostics)));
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

static void controls() {
    const Json names={"set_approval_mode","restart_1c_session","close_1c_session"};
    const Json flags={"set_approval_mode_v1","restart_1c_session_v1","close_1c_session_v1"};
    for(unsigned form=0; form<8; ++form) {
        Json details={{"build","test"}};
        auto offered=Features::offer(true,true,true);
        auto expected=Json::array();
        for(unsigned i=0;i<3;++i) {
            details[flags[i].get<std::string>()]=(form&(1<<i)) ? Json(true) : Json("true");
            if(form&(1<<i)) {
                offered.push_back(flags[i]);
                expected.push_back(names[i]);
            }
        }
        auto local=takeControls(details);
        check(details==Json{{"build","test"}} && local==expected && Features::offer(true,true,true,local)==offered);
        for(unsigned proxy=0;proxy<8;++proxy) {
            auto caps=capabilities;
            if(proxy&6) {
                caps.push_back("close_ack");
                caps.push_back("recovery_v1");
            }
            auto enabled=Json::array();
            for(unsigned i=0;i<3;++i) if(proxy&(1<<i)) {
                caps.push_back(flags[i]);
                enabled.push_back(names[i]);
            }
            if(proxy&~form) {
                reject([&]{Features::select(caps,true,true,true,local);});
                continue;
            }
            auto selected=Features::select(caps,true,true,true,local);
            check(selected.controls==enabled && selected.acceptsTools(withControls(allowedTools,enabled)));
            check(selected.acceptsTools(withControls(readTools,enabled)));
            check(selected.acceptsTools(allowedTools)==enabled.empty());
            check(!selected.acceptsTools(withControls(formTools,enabled)));
            auto wrong=withControls(allowedTools,enabled);
            wrong.push_back("close_1c_session");
            check(!selected.acceptsTools(wrong));
            auto full=capabilities;
            full.push_back("close_ack");
            full.push_back("recovery_v1");
            full.push_back("form_reads_v1");
            full.push_back("direct_code_v1");
            for(unsigned i=0;i<3;++i) if(proxy&(1<<i)) full.push_back(flags[i]);
            selected=Features::select(full,true,true,true,local);
            check(selected.acceptsTools(withControls(formTools,enabled)));
            check(!selected.acceptsTools(withControls(allowedTools,enabled)));
        }
    }
    for(auto mode:{"deny","ask","session_allow"}) validateControl(names[0],Json{{"mode",mode}});
    for(auto args:{Json::object(),Json{{"MODE","ask"}},Json{{"mode",true}},Json{{"mode","ask "}},
                   Json{{"mode","allow"}},Json{{"mode","deny"},{"extra",1}}})
        reject([&]{validateControl(names[0],args);});
    for(unsigned i:{1,2}) {
        validateControl(names[i],Json::object());
        reject([&]{validateControl(names[i],Json{{"mode","ask"}});});
        reject([&]{validateControl(names[i],Json::array());});
        for(const auto* dependency:{"","close_ack","recovery_v1"}) {
            auto caps=capabilities;
            if(*dependency) caps.push_back(dependency);
            caps.push_back(flags[i]);
            reject([&]{Features::select(caps,true,false,false,names);});
        }
    }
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
    unsupported.debugRelay=true;
    check(unsupported.next(type,raw) && type==DebugRequest);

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
void disconnectDuringDebug(std::future<std::string>,std::function<void()>);

// Inject only the worker boundary. This uses the real queue and persistence
// checks with an in-memory profile. No WTS channel or user profile is opened.
struct DvcQueueTest {
    static void debugJournal() {
        DvcTransport t;
        const auto stream=uuid();
        t.journalStream_=stream;
        t.journal_=":journal:batch";
        t.status_=":ready";
        check(t.Next()==":ready" && t.Next()==":journal:batch" && t.Next().empty());
        check(!t.Mark(uuid(),"journal:7") && !t.Mark(stream,"journal:bad"));
        check(t.Mark(stream,"journal:7") && t.journalAck_=="7");
        check(!t.Mark(stream,"running") && t.response_.empty() && t.job_.empty());
    }

    static void debugDisconnect() {
        for(bool exit:{false,true}) {
            DvcTransport t;
            const auto id=uuid();
            t.id_=id;
            t.deadline_=GetTickCount64()+60000;
            t.phase_=exit?DvcTransport::Phase::Replied:DvcTransport::Phase::Offered;
            if(exit) check(t.HoldReady(id) && t.Next()==":exit_saved:"+id);
            std::promise<void> invalidated;
            auto done=invalidated.get_future();
            bool revokedBeforeJoin=false;
            // Hold the mock ping until revocation. A join in the wrong order
            // fails this test after a bounded wait instead of deadlocking.
            auto ping=std::async(std::launch::async,[&] {
                revokedBeforeJoin=done.wait_for(std::chrono::seconds(3))==std::future_status::ready &&
                                  !t.Mark(id,exit?"commit_exit":"running");
                return std::string();
            });
            std::string body;
            try {
                disconnectDuringDebug(std::move(ping),[&] {
                    bool shortened;
                    body=t.TakeReply(true,shortened);
                    invalidated.set_value();
                });
                check(false);
            } catch(const Disconnected&) {}
            check(revokedBeforeJoin && t.Next()==":permissions_reset");
            if(exit) check(body.empty());
            else check(parse(body).at("error")=="approval_stale");
        }
    }

    static void exits() {
        const auto id=uuid();
        const Json key={{"operation_id",id},{"origin",uuid()},{"delivery_id",uuid()},{"fp",sha("request")}};
        const Json initial={{"pending",key}};
        for(const auto* command:{"close_1c_session","restart_1c_session"}) {
            const Json ok={{"id",id},{"success",true},{"session_action",command},
                           {"action_status","accepted"},{"action_outcome","unknown"}};
            auto ack=key;
            ack["generation"]=key.at("origin");
            ack["digest"]=sha(ok.dump());
            Profile pending{initial,initial};
            persistReply(pending,ok.dump(),false);
            auto failed=pending;
            failed.writeError=true;
            reject([&]{persistAck(failed,ack,ack,command);});
            check(failed.disk==pending.disk);
            for(const auto* field:{"operation_id","origin","generation","delivery_id","fp","digest"}) {
                auto wrong=ack;
                wrong[field]=uuid();
                reject([&]{persistAck(pending,ack,wrong,command);});
                check(pending.disk==pending.data);
            }
            for(const auto* field:{"success","session_action","action_status","action_outcome"}) {
                auto invalid=ok;
                if(std::string(field)=="success") invalid[field]=false;
                else invalid.erase(field);
                Profile bad{initial,initial};
                persistReply(bad,invalid.dump(),false);
                auto current=ack;
                current["digest"]=sha(invalid.dump());
                check(persistAck(bad,current,current,command).empty());
            }
            auto resumed=ack;
            resumed["generation"]=uuid();
            auto replay=pending;
            check(persistAck(replay,resumed,resumed,command).empty() && !replay.disk.contains("pending"));
            replay=pending;
            check(persistAck(replay,ack,ack,"").empty());
            replay=pending;
            check(persistAck(replay,ack,ack,std::string(command)=="close_1c_session"?
                             "restart_1c_session":"close_1c_session").empty());
            for(const std::string fault:{"","expired","disconnected","before_synced","stopped","early","late","wrong_id","missing_start"}) {
                DvcTransport t;
                t.phase_=DvcTransport::Phase::Offered;
                t.id_=id;
                t.deadline_=GetTickCount64()+60000;
                t.job_=command;
                check(!t.Mark(id,"running") && t.Next()==command);
                if(fault!="missing_start") check(t.Mark(id,"running") && !t.Mark(id,"running"));
                check(t.Reply(id,ok.dump())==ReplyStatus::Full && t.Next().empty());
                bool shortened;
                Profile profile{initial,initial};
                persistReply(profile,t.TakeReply(false,shortened),false);
                check(!shortened && t.Next().empty() && !t.Mark(id,"commit_exit"));
                auto grant=persistAck(profile,ack,ack,command);
                check(grant==id && profile.disk.at("last")==id && t.Next().empty());
                if(fault=="early") t.deadline_=0;
                if(fault=="wrong_id") grant=uuid();
                if(fault=="before_synced") {
                    t.TakeReply(true,shortened);
                    check(t.Next()==":permissions_reset");
                }
                if(fault=="early" || fault=="wrong_id" || fault=="missing_start" || fault=="before_synced") {
                    check(!t.HoldReady(grant) && t.Next().empty() && !t.Mark(id,"commit_exit"));
                    continue;
                }
                check(t.HoldReady(grant) && !t.Mark(id,"commit_exit"));
                if(fault=="expired") {
                    t.deadline_=0;
                    check(t.Next().empty() && !t.HoldReady(grant));
                    continue;
                }
                check(t.Next()==":exit_saved:"+id && t.Next().empty() && t.HoldReady(grant));
                check(!t.Mark(uuid(),"commit_exit") && t.Reply(id,ok.dump())==ReplyStatus::Unavailable);
                if(fault=="late") t.deadline_=0;
                if(fault=="disconnected") {
                    t.TakeReply(true,shortened);
                    check(t.Next()==":permissions_reset" && !t.HoldReady(grant));
                }
                if(fault=="stopped") t.CloseQueue();
                check(t.Mark(id,"commit_exit")==fault.empty());
                check(!t.Mark(id,"commit_exit"));
                if(fault.empty()) {
                    t.deadline_=0;
                    check(t.HoldReady(grant) && t.Next().empty());
                }
            }
        }
        for(bool disconnected:{true,false}) {
            DvcTransport t;
            t.id_=id;
            t.phase_=DvcTransport::Phase::Offered;
            t.deadline_=disconnected?GetTickCount64()+60000:0;
            bool shortened;
            auto denied=parse(t.TakeReply(disconnected,shortened));
            check(!t.Mark(id,"running") && denied.at("success")==false && denied.at("id")==id);
        }
    }

    static void run() {
        const auto id=uuid();
        DvcTransport replacement;
        replacement.Status("ready");
        replacement.id_=id;
        replacement.job_="first";
        replacement.deadline_=GetTickCount64()+60000;
        check(replacement.Next()==":ready" && replacement.Next()=="first" && replacement.Next().empty());
        replacement.Status("ready");
        bool ignored;
        replacement.TakeReply(true,ignored);
        check(replacement.Next()==":permissions_reset" && replacement.Next().empty());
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

// Exercise the real header/body callbacks without opening a listening port.
struct DebugResponseStub {
    size_t length=0;
    int status=200;
    uint64_t get_header_value_u64(const char*) const { return length; }
};
struct DebugRequestStub {
    std::function<bool(const DebugResponseStub&)> response_handler;
    std::function<bool(const char*,size_t,uint64_t,uint64_t)> content_receiver;
};
struct DebugClientStub {
    DebugResponseStub response;
    size_t bytes=0,delivered=0;
    bool waitForHeaders=false,stopped=false;
    std::promise<void> shutdown;
    std::future<void> interrupted=shutdown.get_future();
    const DebugResponseStub* send(const DebugRequestStub& request) {
        if(waitForHeaders) {
            interrupted.wait_for(std::chrono::seconds(3));
            return nullptr;
        }
        if(response.status==204) return &response;
        if(!request.response_handler(response)) return nullptr;
        const std::string block(65536,'x');
        while(delivered<bytes) {
            const auto count=std::min(bytes-delivered,block.size());
            if(!request.content_receiver(block.data(),count,0,count)) return nullptr;
            delivered+=count;
        }
        return &response;
    }
    void stop() {
        if(!stopped) shutdown.set_value();
        stopped=true;
    }
};

static void debugResponseLimits() {
    for(bool ping:{false,true}) for(bool dvc:{false,true}) {
        const auto limit=mcp::dbgsResponseLimit(ping,dvc);
        check(limit==(ping && !dvc?16u:4u)*1024*1024);
        for(bool declared:{false,true}) for(size_t size:{limit-1,limit,limit+1}) {
            DebugClientStub client;
            client.bytes=size;
            if(declared) client.response.length=size;
            auto answer=mcp::receiveDBGS(client,DebugRequestStub{},limit);
            if(size<=limit) {
                check(answer.status==200 && !answer.tooLarge && answer.body.size()==size);
            } else {
                check(!answer.status && answer.tooLarge && answer.body.empty());
                check(client.delivered==(declared?0:limit));
            }
        }
    }
    DebugClientStub empty;
    empty.response.status=204;
    check(mcp::receiveDBGS(empty,DebugRequestStub{},256).status==204);
    DebugClientStub blocked;
    blocked.waitForHeaders=true;
    auto answer=mcp::receiveDBGS(blocked,DebugRequestStub{},256,std::chrono::milliseconds(100));
    check(blocked.stopped && !answer.status && !answer.tooLarge && answer.body.empty());
}

static void debugNegotiation() {
    auto caps=Features::offer(true,true,true,controlTools,true);
    // Welcome selects only one of monitor_details and status_version_v1.
    caps.erase(caps.begin()+capabilities.size()+1);
    reject([&]{Features::select(caps,true,true,true,controlTools);});
    const auto selected=Features::select(caps,true,true,true,controlTools,true);
    check(selected.debugRelay && selected.debugAlias && caps.back()=="debug_alias_v1");
    check(!selected.debugJournal);
    auto withJournal=caps;
    withJournal.push_back("debug_journal_v1");
    reject([&]{Features::select(withJournal,true,true,true,controlTools,true);});
    check(Features::select(withJournal,true,true,true,controlTools,true,true).debugJournal);
    withJournal.erase(withJournal.end()-2);
    check(Features::select(withJournal,true,true,true,controlTools,true,true).debugJournal);
    withJournal.erase(withJournal.end()-2);
    reject([&]{Features::select(withJournal,true,true,true,controlTools,true,true);});
    auto legacy=caps;
    legacy.erase(legacy.end()-1);
    auto old=Features::select(legacy,true,true,true,controlTools,true);
    check(old.debugRelay && !old.debugAlias);
    auto invalid=caps;
    invalid.erase(invalid.end()-2);
    reject([&]{Features::select(invalid,true,true,true,controlTools,true);});
    invalid=caps;
    invalid.push_back("debug_alias_v1");
    reject([&]{Features::select(invalid,true,true,true,controlTools,true);});
    check(!Features::select(capabilities,true,true,true,controlTools,true).debugRelay);
    for(auto invalid:{Json{{"port",-1},{"number",2}},Json{{"port",65536},{"number",1}},
                      Json{{"port",1550},{"number",0}},Json{{"port","1550"},{"number",1}},
                      Json{{"port",1550},{"number",1},{"host","other"}}}) {
        Json report={{"debug_relay_v1",invalid}};
        check(takeDebugEndpoint(report).is_null() && report.empty());
    }
    Json valid={{"port",1550},{"number",42}},report={{"debug_relay_v1",valid}};
    check(takeDebugEndpoint(report)==valid && report.empty());
    valid["instance"]=uuid();
    report["debug_relay_v1"]=valid;
    check(takeDebugEndpoint(report)==valid && report.empty());
    valid["instance"]="invalid";
    report["debug_relay_v1"]=valid;
    check(takeDebugEndpoint(report).is_null() && report.empty());
}

int main() try {
    debugResponseLimits();
    std::cout<<"DBGS response headers, chunks, empty ping and total timeout OK\n";
    debugNegotiation();
    debugJournalTimeBoundary();
    debugCleanup();
    debugAliasCleanup();
    std::cout<<"DVC owned UI cleanup and explicit profile handoff OK\n";
    negotiation();
    controls();
    boundaries();
    recovery();
    missingResult();
#ifdef MCPHTTPTRANSPORT_DVC_TEST
    mcp::DvcQueueTest::run();
    mcp::DvcQueueTest::exits();
    mcp::DvcQueueTest::debugDisconnect();
    mcp::DvcQueueTest::debugJournal();
    std::cout<<"DVC journal negotiation and independent ACK OK\n";
    std::cout<<"DVC admission revoked before pending debugger join OK\n";
    std::cout<<"DVC control negotiation, one-shot exit, expiry and ACK faults OK\n";
    std::cout<<"DVC reply queue closure and final drain OK\n";
#endif
    std::cout<<"DVC negotiation, limits, receipt replay and missing result recovery OK\n";
    return 0;
} catch(const Rejected& e) {
    std::cerr<<"Unexpected rejection: "<<e.reason<<"\n";
    return 1;
} catch(const std::exception& e) {
    std::cerr<<e.what()<<"\n";
    return 1;
}
