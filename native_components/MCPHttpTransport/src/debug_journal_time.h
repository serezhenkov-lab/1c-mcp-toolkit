#pragma once

#include <cstdint>
#include <ctime>
#include <string>

namespace mcp {

// The form and GoProxy must use the same instant even at a second boundary.
inline std::string DebugJournalTime(std::int64_t epoch_ms) {
    const auto seconds = static_cast<std::time_t>(epoch_ms / 1000);
    std::tm local{};
#ifdef _WIN32
    if (localtime_s(&local, &seconds) != 0) return {};
#else
    if (!localtime_r(&seconds, &local)) return {};
#endif
    char value[15]{};
    std::strftime(value, sizeof(value), "%Y%m%d%H%M%S", &local);
    return value;
}

} // namespace mcp
