// Disposable build only. No HTTP listener, no general command forwarding.
    if (queued || (port!=49610 && port!=49611)) return false;
    running_.store(true);
    server_thread_ = std::thread([this, port]() {
        using Json = nlohmann::json;
        try {
            wchar_t mode[16]{};
            GetEnvironmentVariableW(L"MCPQ61_MODE",mode,16);
            const bool flight=!wcscmp(mode,L"inflight");
            const bool crash=!wcscmp(mode,L"crash");
            const bool timeoutTest=!wcscmp(mode,L"timeout");
            const bool restore=!wcscmp(mode,L"restore");
            const bool reconnect=!wcscmp(mode,L"reconnect");
            const bool soak=reconnect || !wcscmp(mode,L"soak");
            std::string previous;
            DWORD lost=0;
            ULONGLONG sinceLoss=restore ? GetTickCount64() : 0;
            for(int epoch=0;epoch<=(reconnect?1:0) && !stopped_.load();++epoch) {
                if(epoch || restore) Sleep(500);
                dvc61::Endpoint io(port==49610);
                if(!io.h || !io.send(hello61)) {
                    if((epoch && GetTickCount64()-sinceLoss<300000) ||
                       (restore && GetTickCount64()-sinceLoss<30000)) { --epoch; continue; }
                    break;
                }
                if(restore) { dvc61::serveDisk(io); break; }
                bool retry=false;
                int count=0;
                while(count<41 && !stopped_.load()) {
                    std::string text;
                    if(!io.read(text,soak)) {
                        // Only the planned idle boundary is eligible. Never replay a job.
                        if(reconnect && epoch==0 && count==21) {
                            retry=true;
                            lost=io.lastError;
                            sinceLoss=GetTickCount64();
                        }
                        break;
                    }
                    if(text.empty()) continue;
                    auto job=Json::parse(text);
                    auto id=job.at("id").get<std::string>();
                    const Json args={{"query",u8"ВЫБРАТЬ 42 КАК Ответ"}};
                    if(id.empty() || id.size()>80 || id==previous || job.at("tool")!="execute_query"
                       || job.at("params")!=args) break;
                    previous=id;
                    ++count;
                    httplib::Request req;
                    httplib::Response res;
                    req.method="POST";
                    req.path="/api/execute_query";
                    req.target=req.path;
                    req.remote_addr="127.0.0.1";
                    req.set_header("Content-Type","application/json");
                    req.body=job.at("params").dump();
                    auto start=std::chrono::steady_clock::now();
                    Json before;
                    if(soak) before=dvc61::sample();
                    if(flight || crash || timeoutTest) {
                        {
                            dvc61::Flight f(io,id,flight ? Json(nullptr) : job,crash);
                            HandleRequest(req,res,"REQUEST");
                            if(flight) f.recover(job,res.status,res.body);
                        }
                        if(timeoutTest && res.status==200 && io.send("pending")) dvc61::serveDisk(io);
                        break;
                    }
                    HandleRequest(req,res,"REQUEST");
                    auto us=std::chrono::duration_cast<std::chrono::microseconds>(
                        std::chrono::steady_clock::now()-start).count();
                    Json reply={{"id",id},{"status",res.status},{"us",us},{"body",res.body}};
                    if(soak) {
                        reply["metrics"]={{"before",before},{"after",dvc61::sample()},
                            {"epoch",epoch},{"timeouts",io.idle},{"lost",lost},
                            {"recovery_ms",epoch ? GetTickCount64()-sinceLoss : 0}};
                    }
                    if(!io.send(reply.dump())) break;
                    if(count==41 && !io.local) {
                        // Write only queues the response. Keep the DVC alive until the
                        // plugin has forwarded it or the bounded read has expired.
                        std::string receipt;
                        if(!io.read(receipt) || receipt!="forwarded:41") break;
                        dvc61::recordReceipt(id);
                    }
                }
                if(!retry) break;
            }
        } catch (...) { /* Malformed frame or disconnected client: fail closed. */ }
        running_.store(false);
    });
    return true;
