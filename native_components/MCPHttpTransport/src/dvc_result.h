#pragma once
#include "dvc_store.h"

namespace mcp::dvc {
inline const Json capabilities={"binding","journal","resume","approval"};
inline const Json readTools={"execute_query","get_metadata"};
inline const Json allowedTools={"execute_query","get_metadata","execute_code"};
inline const Json formTools={"execute_query","get_metadata","execute_code","get_event_log",
    "get_object_by_link","get_link_of_object","find_references_to_object",
    "get_access_rights","get_bsl_syntax_help","get_screenshot"};

// The DLL may be newer than the form. Only the form can opt into the
// extended dispatcher. Strip the local marker before sending diagnostics.
inline bool takeFormFlag(Json& report,const char* name) {
    if(!report.is_object()) return false;
    const bool enabled=report.contains(name) && report.at(name)==true;
    report.erase(name);
    return enabled;
}

struct Features {
    bool monitor=false, versions=false, closeAck=false, shortResult=false, recovery=false, formReads=false, directCode=false;

    static Json offer(bool hasReport,bool extended=false,bool direct=false) {
        auto caps=capabilities;
        if(hasReport) {
            caps.push_back("monitor_details");
            caps.push_back("status_version_v1");
        }
        caps.push_back("close_ack");
        caps.push_back("short_result_v1");
        caps.push_back("recovery_v1");
        if(extended) caps.push_back("form_reads_v1");
        if(direct) caps.push_back("direct_code_v1");
        return caps;
    }

    static Features select(const Json& caps,bool hasReport,bool extended=false,bool direct=false) {
        check(caps.is_array());
        Features f;
        auto expected=capabilities;
        auto take=[&](const char* name) {
            if(expected.size()>=caps.size() || caps[expected.size()]!=name) return false;
            expected.push_back(name);
            return true;
        };
        f.monitor=hasReport && take("monitor_details");
        f.versions=hasReport && !f.monitor && take("status_version_v1");
        f.closeAck=take("close_ack");
        f.shortResult=take("short_result_v1");
        f.recovery=take("recovery_v1");
        f.formReads=extended && take("form_reads_v1");
        f.directCode=direct && take("direct_code_v1");
        check(caps==expected);
        return f;
    }

    bool acceptsTools(const Json& tools) const {
        return formReads ? tools==formTools :
            (tools==allowedTools || (!directCode && tools==readTools));
    }

    void addDetails(Json& bound,const Json& report) const {
        if(monitor) bound["details"]=report;
        if(!versions) return;
        // A passive status must not carry addresses, user or database names.
        Json fields={{"details_version",1}};
        for(const auto* name:{"build","platform_version","release"}) {
            auto it=report.find(name);
            if(it!=report.end() && it->is_string()) fields[name]=*it;
        }
        bound["details"]=std::move(fields);
    }
};

// ReplyDvcWithStatus reports admission to the local queue, never a remote ACK.
enum class ReplyStatus { Unavailable=0, Full=1, Short=2, LegacyLimit=3 };

inline ReplyStatus limitReply(const std::string& id,std::string& body,bool negotiated,const std::string& outcome) {
    if(body.size()<=maxResult) return ReplyStatus::Full;
    Json reply={{"id",id},{"success",false},{"error","message_too_large"}};
    // The legacy form does not pass an execution outcome. Never infer one
    // from a transport error or construct a partial result for an old peer.
    if(!negotiated || outcome.empty()) {
        body=reply.dump();
        return ReplyStatus::LegacyLimit;
    }
    if(outcome=="mode_deny" || outcome=="user_declined" || outcome=="approval_stale") {
        reply["execution_outcome"]="rejected";
        reply["rejection_reason"]=outcome;
    } else {
        reply["execution_outcome"]=outcome=="succeeded" || outcome=="failed" ? outcome : "unknown";
    }
    reply["result_available"]=false;
    body=reply.dump();
    return ReplyStatus::Short;
}

// Keep a pending short receipt opaque to previous DLLs. They refuse to
// restart a pending delivery without a complete 'body' in the profile.
inline bool hasReply(const Json& state) {
    return state.contains("body") || state.contains("short_body");
}

template<class Profile>
void persistReply(Profile& profile,std::string body,bool shortened) {
    auto& state=profile.data;
    auto reply=parse(body);
    check(reply.at("id")==state.at("pending").at("operation_id") && reply.at("success").is_boolean()
          && !reply.contains("lifecycle_event") && reply.contains("execution_outcome")==shortened,"invalid_reply");
    state[shortened?"short_body":"body"]=std::move(body);
    profile.save();
}

inline const std::string& storedReply(const Json& state,bool negotiated) {
    bool shortened=state.contains("short_body");
    check(!shortened || (negotiated && !state.contains("body")),"reconciliation_required");
    return state.at(shortened?"short_body":"body").get_ref<const std::string&>();
}

inline void acknowledge(Json& state,const Json& receipt,const Json& ack) {
    check(ack==receipt,"reconciliation_required");
    state["last"]=ack.at("operation_id");
    state.erase("pending");
    state.erase("body");
    state.erase("short_body");
}

// Snapshot once per worker, not once per link. A live form may still return a
// result while the pipe is being reopened. Only a cold start can lack a writer.
class MissingResult {
    Json cold,reported;
    bool negotiated=false;
public:
    explicit MissingResult(const Json& state) {
        if(!state.contains("pending") || hasReply(state)) return;
        cold=state.at("pending");
        check(cold.is_object() && cold.size()==4 && validUuid(state.at("proxy_id")) &&
              validUuid(cold.at("operation_id")) && validUuid(cold.at("delivery_id")) &&
              validUuid(cold.at("origin")),"reconciliation_required");
        const auto& fp=cold.at("fp").get_ref<const std::string&>();
        check(fp.size()==64 && fp.find_first_not_of("0123456789abcdef")==std::string::npos,
              "reconciliation_required");
    }

    void welcome(bool supported) {
        reported=nullptr;
        negotiated=supported;
        check(cold.is_null() || negotiated,"recovery_unsupported");
    }

    bool resume(const Json& state,const std::string& generation,const Json& message) {
        auto key=state.at("pending");
        key["generation"]=generation;
        check(message==key && reported.is_null(),"reconciliation_required");
        if(cold.is_null() || hasReply(state)) return false;
        check(negotiated && state.at("pending")==cold,"reconciliation_required");
        reported=std::move(key);
        return true;
    }

    template<class Profile>
    void reconcile(Profile& profile,const Json& message) {
        auto& state=profile.data;
        check(negotiated && !reported.is_null() && message==reported && !hasReply(state) &&
              state.at("pending")==cold,"reconciliation_required");
        auto previous=state;
        state["last"]=cold.at("operation_id");
        state.erase("pending");
        try { profile.save(); }
        catch(...) { state.swap(previous); throw; }
        cold=reported=nullptr;
    }
};
}
