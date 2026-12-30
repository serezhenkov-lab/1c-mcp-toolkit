#pragma once
#include "dvc_store.h"
#include <mutex>
#include <string_view>

namespace mcp::dvc {
// A broken wire cannot carry GoProxy's normal detach. Keep only the UI
// registered on this generation. Never infer ownership from a query or a
// breakpoint, and never close a debugger reserved for profile recovery.
class DebugUI {
    std::mutex lock;
    // Match the two known request envelopes exactly. Never save or replay
    // an XML fragment from the network as part of our own cleanup request.
    static constexpr const char* header=
        "<?xml version=\"1.0\" encoding=\"UTF-8\"?>"
        "<request xmlns=\"http://v8.1c.ru/8.3/debugger/debugRDBGRequestResponse\""
        " xmlns:bd=\"http://v8.1c.ru/8.3/debugger/debugBaseData\""
        " xmlns:calc=\"http://v8.1c.ru/8.3/debugger/debugCalculations\""
        " xmlns:xsi=\"http://www.w3.org/2001/XMLSchema-instance\">";
    struct Key {
        std::string alias,id;
        bool qualified=false;
    } owner;
    bool retained=false;

    // Same restricted Ref alphabet as the agent. Reject XML syntax, control
    // characters, invalid UTF-8 and values too long for a registration.
    static bool validRef(std::string_view value) {
        if(value.empty() || value.size()>512 || value.back()==' ') return false;
        wchar_t name[128];
        WORD kind[128];
        const int n=MultiByteToWideChar(CP_UTF8,MB_ERR_INVALID_CHARS,value.data(),int(value.size()),name,128);
        if(!n || !GetStringTypeW(CT_CTYPE1,name,n,kind)) return false;
        for(int i=0;i<n;++i) {
            const auto c=name[i];
            if(c==L'_' || (i>0 && (c==L' ' || c==L'-' || c==L'.'))) continue;
            if(!(kind[i]&(C1_ALPHA|C1_DIGIT))) return false;
        }
        return true;
    }

    static bool parseKey(const Json& request,bool allowAlias,Key& key) {
        std::string_view body=request.at("body").get_ref<const std::string&>();
        auto take=[&](std::string_view token) {
            if(body.substr(0,token.size())!=token) return false;
            body.remove_prefix(token.size());
            return true;
        };
        key.qualified=take(header);
        if((!key.qualified && !take("<request>")) || !take("<infoBaseAlias>")) return false;
        const auto alias=body.substr(0,body.find('<'));
        if(alias!="DefAlias" && (!allowAlias || !validRef(alias))) return false;
        key.alias=alias;
        body.remove_prefix(alias.size());
        if(!take("</infoBaseAlias><idOfDebuggerUI>")) return false;
        key.id=body.substr(0,36);
        if(!validUuid(key.id)) return false;
        body.remove_prefix(36);
        if(!take("</idOfDebuggerUI>")) return false;
        const auto& cmd=request.at("cmd");
        if(cmd=="attachDebugUI")
            return body=="<options><foregroundAbility>true</foregroundAbility></options></request>";
        if(cmd=="detachDebugUI") return body=="</request>";
        if(cmd!="setMeasureMode" || !take("<measureModeSeanceID>")) return false;
        const auto measure=std::string(body.substr(0,36));
        if(!validUuid(measure) && measure!="00000000-0000-0000-0000-000000000000") return false;
        body.remove_prefix(36);
        return body=="</measureModeSeanceID></request>";
    }
public:
    static bool canAttach(const Json& request,bool allowAlias) {
        Key key;
        return request.at("cmd")=="attachDebugUI" && parseKey(request,allowAlias,key);
    }

    void observed(const Json& request,const Json& result,bool allowAlias=false) {
        const auto& cmd=request.at("cmd");
        if((cmd!="attachDebugUI" && cmd!="detachDebugUI" && cmd!="setMeasureMode") ||
           result.value("status",0)!=200) return;
        const auto& response=result.at("body").get_ref<const std::string&>();
        Key key;
        if(!parseKey(request,allowAlias,key)) return;
        std::lock_guard<std::mutex> guard(lock);
        if(cmd=="attachDebugUI") {
            if(owner.id.empty() && response.find(">registered<")!=std::string::npos)
                owner=std::move(key);
        } else if(owner.id==key.id && owner.alias==key.alias) {
            if(cmd=="detachDebugUI") {
                owner={};
                retained=false;
            } else {
                retained=request.value("retain",false);
            }
        }
    }

    Json cleanup() const {
        if(owner.id.empty() || retained) return nullptr;
        std::string body=owner.qualified?header:"<request>";
        body+="<infoBaseAlias>"+owner.alias+"</infoBaseAlias><idOfDebuggerUI>"+owner.id+"</idOfDebuggerUI></request>";
        return {{"cmd","detachDebugUI"},{"dbgui",""},{"body",body}};
    }
};
}
