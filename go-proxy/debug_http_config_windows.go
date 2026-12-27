package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// The dbgs host is always loopback. Bind the Toolkit registration and the
// dbgs infobase independently: neither identifier can substitute for the other.
type httpDebugConfig struct {
	DatabaseID        string `json:"database_id"`
	Port              int    `json:"port"`
	InfobaseID        string `json:"infobase_id"`
	ShareFileProfiles bool   `json:"share_file_profiles,omitempty"`
}

func (cfg settings) validateDebugHTTPChannels() error {
	if len(cfg.DebugHTTPChannels) == 0 {
		return nil
	}
	if !cfg.AutoRegister || len(cfg.DebugHTTPChannels) > maxBindings {
		return errors.New("debug_http_channels requires auto_register and at most 128 names")
	}
	names := make(map[string]string, len(cfg.DebugHTTPChannels))
	ports := map[int]bool{cfg.Port: true, cfg.debugPort: true}
	for name, entry := range cfg.DebugHTTPChannels {
		key := strings.ToLower(name)
		if !validChannel.MatchString(name) || !filepath.IsLocal(name) || names[key] != "" {
			return errors.New("invalid or conflicting debug_http_channels entry")
		}
		names[key] = name
		if entry.Port < 1 || entry.Port > 65535 || ports[entry.Port] {
			return fmt.Errorf("invalid or conflicting dbgs port for HTTP channel %q", name)
		}
		ports[entry.Port] = true
		if !databaseID.MatchString(entry.DatabaseID) {
			return fmt.Errorf("invalid database_id for HTTP channel %q", name)
		}
		if !canonical(entry.InfobaseID) || entry.InfobaseID == uuid.Nil.String() {
			return fmt.Errorf("invalid infobase_id for HTTP channel %q", name)
		}
		if entry.ShareFileProfiles {
			endpoint, err := parseFileDebugEndpoint(cfg.DebugFileEndpoints[name])
			if !slices.Contains(cfg.DebugFileChannels, name) || err != nil ||
				endpoint.host != "127.0.0.1" || endpoint.port != entry.Port {
				return fmt.Errorf("share_file_profiles requires debug_file_channels and the same loopback dbgs in debug_file_endpoints for %q", name)
			}
		}
	}
	// A channel may change transports, but its registered spelling must match.
	for _, group := range [][]string{cfg.Channels, cfg.DebugFileChannels, {cfg.httpChannel}} {
		for _, name := range group {
			if other := names[strings.ToLower(name)]; other != "" && name != other {
				return fmt.Errorf("conflicting spelling for HTTP debug channel %q", other)
			}
		}
	}
	return nil
}
