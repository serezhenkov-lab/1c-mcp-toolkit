#pragma once

#include <atomic>
#include <filesystem>
#include <string>
#include <thread>

namespace mcp {

class FileDebugRelay {
public:
    ~FileDebugRelay();
    bool Start(const std::filesystem::path& directory, std::string host, int port);
    void Stop();

private:
    void Run(std::filesystem::path directory, std::string host, int port);
    std::atomic<bool> stopped_{true};
    std::thread worker_;
};

} // namespace mcp
