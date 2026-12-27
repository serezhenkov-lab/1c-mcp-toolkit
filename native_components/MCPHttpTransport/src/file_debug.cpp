#include "file_debug.h"
#include "dbgs_limits.h"

#define CPPHTTPLIB_NO_EXCEPTIONS
#include "httplib.h"
#include <nlohmann/json.hpp>

#include <chrono>
#include <fstream>
#include <string>
#include <unordered_set>

namespace mcp {
namespace {
using json = nlohmann::json;
namespace fs = std::filesystem;

constexpr auto request_suffix = ".dbgs-request";
constexpr auto response_suffix = ".dbgs-response";
constexpr size_t request_limit = 6 * (64 << 10) + 4096;

bool IsUUID(const std::string& value) {
    if (value.size() != 36) return false;
    for (size_t i = 0; i < value.size(); ++i) {
        const auto ch = value[i];
        if (i == 8 || i == 13 || i == 18 || i == 23) {
            if (ch != '-') return false;
        } else if (!((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f'))) {
            return false;
        }
    }
    return true;
}

json ContactDBGS(httplib::Client& client, const json& request, bool dvc=false) {
    const std::string command = request.at("cmd");
    const std::string debugger = request.at("dbgui");
    const auto& body = request.at("body").get_ref<const std::string&>();
    static const std::unordered_set<std::string> commands{
        "attachDebugUI", "detachDebugUI", "getDbgAllTargetStates", "attachDetachDbgTargets",
        "setBreakpoints", "pingDebugUIParams", "evalLocalVariables", "step", "setMeasureMode"
    };
    if (!commands.count(command) || body.size() > (64 << 10) ||
        (command == "pingDebugUIParams" ? !IsUUID(debugger) : !debugger.empty())) {
        return {{"error", "Invalid dbgs file request"}};
    }
    std::string endpoint = "/e1crdbg/rdbg?cmd=" + command;
    if (!debugger.empty()) endpoint += "&dbgui=" + debugger;
    httplib::Request post;
    post.method = "POST";
    post.path = endpoint;
    post.headers = {{"User-Agent", "1CV8"}, {"Accept", "application/xml"},
                    {"Content-Type", "application/xml; charset=utf-8"}};
    post.body = body;
    // dbgs 8.3.27 holds an empty ping for five seconds before returning 204.
    const bool ping = command == "pingDebugUIParams";
    client.set_read_timeout(ping ? 6 : 3);
    DBGSResponse response;
    try {
        response = receiveDBGS(client, std::move(post), dbgsResponseLimit(ping,dvc));
    } catch (const std::system_error&) {
        return {{"error", "Cannot reach the configured dbgs from the 1C client host"}};
    }
    if (response.tooLarge) {
        if (dvc) return {{"error", "debug_response_too_large"}};
        return {{"error", ping ? "dbgs ping exceeds 16 MiB" : "dbgs response exceeds 4 MiB"}};
    }
    if (!response.status) return {{"error", "Cannot reach the configured dbgs from the 1C client host"}};
    return {{"status", response.status}, {"body", std::move(response.body)}};
}

void Answer(const fs::path& path, const fs::path& response, httplib::Client& client) {
    std::error_code error;
    const auto size = fs::file_size(path, error);
    if (error) return;
    json request;
    if (size <= request_limit) {
        std::ifstream stream(path, std::ios::binary);
        if (!stream) return;
        std::string data(static_cast<size_t>(size), '\0');
        if (!stream.read(data.data(), data.size())) return;
        request = json::parse(data, nullptr, false);
    }
    // Claim before calling dbgs. A timeout can delete a request that has not been claimed.
    if (!fs::remove(path, error)) return;
    json answer;
    try {
        answer = ContactDBGS(client, request);
    } catch (const json::exception&) {
        answer = {{"error", "Invalid dbgs file request"}};
    }
    auto temporary = response;
    temporary += ".tmp";
    {
        std::ofstream stream(temporary, std::ios::binary);
        stream << answer.dump(-1, ' ', false, json::error_handler_t::replace);
        stream.close();
        if (!stream) {
            fs::remove(temporary, error);
            return;
        }
    }
    fs::rename(temporary, response, error);
    if (error) fs::remove(temporary, error);
}
} // namespace

// DVC uses the same fixed debugger command list and size limits as files.
// The endpoint is provided by the form and can only be local to that client.
json ContactLocalDBGS(int port,const json& request) {
    if(port<1 || port>65535) return {{"error","invalid port"}};
    httplib::Client client("127.0.0.1",port);
    client.set_connection_timeout(2);
    client.set_write_timeout(2);
    return ContactDBGS(client,request,true);
}

FileDebugRelay::~FileDebugRelay() { Stop(); }

bool FileDebugRelay::Start(const fs::path& directory, std::string host, int port) {
    std::error_code error;
    if (port < 1 || port > 65535 || host.empty() || host.size() > 253 ||
        host.find_first_not_of("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.-:") != std::string::npos ||
        !fs::is_regular_file(directory / "active", error)) return false;
    Stop();
    stopped_.store(false);
    worker_ = std::thread(&FileDebugRelay::Run, this, directory, host, port);
    return true;
}

void FileDebugRelay::Stop() {
    stopped_.store(true);
    if (worker_.joinable()) worker_.join();
}

void FileDebugRelay::Run(fs::path directory, std::string host, int port) {
    httplib::Client client(host, port);
    client.set_connection_timeout(2);
    client.set_read_timeout(3);
    client.set_write_timeout(2);
    while (!stopped_.load()) {
        std::error_code error;
        if (!fs::exists(directory / "active", error) && !error) break;
        fs::directory_iterator entry(directory, error), end;
        for (; !error && entry != end && !stopped_.load(); entry.increment(error)) {
            // Paths on the redirected drive are wide on Windows. Only ASCII wire filenames are accepted.
            const auto path = entry->path();
            if (path.extension() != request_suffix) continue;
            const auto stem = path.stem().u8string();
            if (!IsUUID(stem)) continue;
            Answer(path, directory / (stem + response_suffix), client);
        }
        std::this_thread::sleep_for(std::chrono::milliseconds(75));
    }
}

} // namespace mcp
