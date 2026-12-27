#pragma once
#include "dvc_store.h"
#include <mutex>

namespace mcp::dvc {
// A broken wire cannot carry GoProxy's normal detach. Keep only the UI
// registered on this generation. Never infer ownership from a query or a
// breakpoint, and never close a debugger reserved for profile recovery.
class DebugUI {
    std::mutex lock;
    std::string prefix;
    bool retained=false;
public:
    void observed(const Json& request,const Json& result) {
        const auto& cmd=request.at("cmd");
        if((cmd!="attachDebugUI" && cmd!="detachDebugUI" && cmd!="setMeasureMode") ||
           result.value("status",0)!=200) return;
        const auto& body=request.at("body").get_ref<const std::string&>();
        const auto& response=result.at("body").get_ref<const std::string&>();
        static const std::string marker="<infoBaseAlias>DefAlias</infoBaseAlias><idOfDebuggerUI>";
        static const std::string end="</idOfDebuggerUI>";
        const auto at=body.find(marker);
        if(at==std::string::npos) return;
        const auto id=at+marker.size();
        if(!validUuid(body.substr(id,36)) || body.compare(id+36,end.size(),end)!=0) return;
        const auto pos=id+36+end.size();
        std::lock_guard<std::mutex> guard(lock);
        if(cmd=="attachDebugUI") {
            if(prefix.empty() && response.find(">registered<")!=std::string::npos &&
               body.substr(pos)=="<options><foregroundAbility>true</foregroundAbility></options></request>")
                prefix=body.substr(0,pos);
        } else if(!prefix.empty() && prefix==body.substr(0,pos)) {
            if(cmd=="detachDebugUI") {
                prefix.clear();
                retained=false;
            } else {
                retained=request.value("retain",false);
            }
        }
    }

    Json cleanup() const {
        if(prefix.empty() || retained) return nullptr;
        return {{"cmd","detachDebugUI"},{"dbgui",""},{"body",prefix+"</request>"}};
    }
};
}
