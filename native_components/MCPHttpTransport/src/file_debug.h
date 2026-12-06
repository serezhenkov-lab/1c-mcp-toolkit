#pragma once

#include <atomic>
#include <filesystem>
#include <thread>

namespace mcp {

class FileDebugRelay {
public:
    ~FileDebugRelay();
    bool Start(const std::filesystem::path& directory, int port);
    void Stop();

private:
    void Run(std::filesystem::path directory, int port);
    std::atomic<bool> stopped_{true};
    std::thread worker_;
};

} // namespace mcp
