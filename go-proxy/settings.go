package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"toolkit-proxy/internal/rdpenv"
)

var validChannel = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")
var debugEndpointHost = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)

type fileDebugEndpoint struct {
	host string
	port int
}

func parseFileDebugEndpoint(address string) (fileDebugEndpoint, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery ||
		parsed.Fragment != "" || parsed.RawFragment != "" || strings.Contains(address, "#") ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawPath != "" {
		return fileDebugEndpoint{}, errors.New("expected an HTTP dbgs address, for example http://ca2:1550")
	}
	host := parsed.Hostname()
	ip, ipErr := netip.ParseAddr(host)
	if (ipErr != nil || ip.Zone() != "") && !debugEndpointHost.MatchString(host) {
		return fileDebugEndpoint{}, errors.New("invalid dbgs host")
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port < 1 || port > 65535 {
		return fileDebugEndpoint{}, errors.New("expected an explicit dbgs port between 1 and 65535")
	}
	return fileDebugEndpoint{host: host, port: port}, nil
}

const defaultCleanupInterval = 24 * time.Hour

type cleanupInterval time.Duration

func (v *cleanupInterval) UnmarshalJSON(raw []byte) error {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if d, err := time.ParseDuration(text); err == nil && d >= time.Minute {
			*v = cleanupInterval(d)
			return nil
		}
	}
	return errors.New("journal_cleanup_interval must be a duration of at least 1m, for example 24h")
}

type settings struct {
	RDPEnvironment                string                        `json:"rdp_environment,omitempty"`
	RequireIdentity               bool                          `json:"require_identity_v2,omitempty"`
	DatabaseAliases               map[string]locationAlias      `json:"database_aliases,omitempty"`
	DatabaseMove                  *databaseMove                 `json:"database_move,omitempty"`
	RDP                           bool                          `json:"rdp_dvc,omitempty"`
	AgentTerminals                map[string]agentOptions       `json:"rdp_agent,omitempty"`
	DiscoveryChannels             []string                      `json:"mcp_discovery_channels"`
	AutoRegister                  bool                          `json:"auto_register,omitempty"`
	Monitor                       monitorSettings               `json:"monitor"`
	JournalCleanupInterval        cleanupInterval               `json:"journal_cleanup_interval"`
	Port                          int                           `json:"port"`
	Channels                      []string                      `json:"channels"`
	DebugHTTPChannels             map[string]httpDebugConfig    `json:"debug_http_channels,omitempty"`
	DebugLocalChannels            map[string]localJournalConfig `json:"debug_local_channels,omitempty"`
	DebugDVCChannels              map[string]dvcDebugConfig     `json:"debug_dvc_channels,omitempty"`
	DebugFileChannels             []string                      `json:"debug_file_channels,omitempty"`
	DebugFileAliases              map[string]string             `json:"debug_file_aliases,omitempty"`
	DebugFileEndpoints            map[string]string             `json:"debug_file_endpoints,omitempty"`
	debugPort                     int
	debugFile                     bool
	localRecovery                 bool
	localReview                   bool
	setMonitorPassword            bool
	configPath                    string
	fileOverride, implicitDefault bool
	configDigest                  string
	fileDebugEndpoints            map[string]fileDebugEndpoint
	fileProfiles                  *profileStore
	httpChannel                   string
	exchange, journal             string
	dormantDVC                    map[string]bool
	removedChannels               map[string]bool // shared with removal under the router lock
}

// Static file channels are already covered by -debug-file. Additional
// permissions are exact names only, never a wildcard or an endpoint alias.
func (cfg settings) validateDebugFileChannels() error {
	if len(cfg.DebugFileChannels) == 0 {
		return nil
	}
	if !cfg.AutoRegister || len(cfg.DebugFileChannels) > maxBindings {
		return errors.New("debug_file_channels requires auto_register and at most 128 names")
	}
	seen := make(map[string]bool)
	for _, name := range cfg.Channels {
		seen[strings.ToLower(name)] = true
	}
	for _, name := range cfg.DebugFileChannels {
		key := strings.ToLower(name)
		if !validChannel.MatchString(name) || !filepath.IsLocal(name) || seen[key] {
			return errors.New("invalid or conflicting debug_file_channels entry")
		}
		seen[key] = true
	}
	return nil
}

func defaultSettings() settings {
	return settings{JournalCleanupInterval: cleanupInterval(defaultCleanupInterval), Monitor: monitorSettings{Enabled: true}}
}

func readSettings() (settings, error) {
	cfg := defaultSettings()
	var config, root, journalPath, httpName, fileName string
	var port int
	flag.StringVar(&config, "config", "", "config.json (default: beside the executable)")
	flag.IntVar(&port, "port", 0, "override loopback port")
	flag.StringVar(&httpName, "http-channel", "", "legacy HTTP channel name")
	flag.StringVar(&fileName, "file-channel", "", "override configured file channels with one channel")
	flag.StringVar(&root, "exchange", "", "file exchange root (default: exchange beside config)")
	flag.StringVar(&journalPath, "journal-copy", "", "path to operations.sqlite3")
	flag.IntVar(&cfg.debugPort, "debug-dbgs-port", 0, "enable experimental /debug/mcp for a local dbgs port")
	flag.BoolVar(&cfg.debugFile, "debug-file", false, "enable debug tools on configured file channels and names in debug_file_channels")
	flag.BoolVar(&cfg.localRecovery, "local-file-recovery", false, "enable fenced recovery only for verified local file clients")
	flag.BoolVar(&cfg.localReview, "local-review", false, "enable owner-only administrative review for an isolated local test process")
	flag.BoolVar(&cfg.setMonitorPassword, "set-monitor-password", false, "set the monitor password for this port and exit")
	flag.Parse()
	if rdpenv.Dev {
		local, err := os.UserCacheDir()
		if err != nil || !filepath.IsAbs(local) || len(filepath.VolumeName(local)) != 2 {
			return cfg, errors.New("missing local dev profile")
		}
		config, root, journalPath, err = devPaths(local, config, root, journalPath, os.Getenv("OPERATION_JOURNAL_DIR"))
		if err != nil {
			return cfg, err
		}
	}
	if cfg.localReview && (!cfg.localRecovery || config == "" || root == "" || journalPath == "") {
		return cfg, errors.New("local review requires local-file-recovery and explicit test paths")
	}
	exe, err := os.Executable()
	if err != nil {
		return cfg, err
	}
	explicit := config != ""
	if !explicit {
		config = filepath.Join(filepath.Dir(exe), "config.json")
	}
	cfg.configPath = config
	raw, err := os.ReadFile(config)
	cfg.fileOverride = fileName != ""
	cfg.implicitDefault = root != "" && !explicit
	cfg.configDigest = digest(raw)
	if err == nil {
		if err = json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}), &cfg); err != nil {
			return cfg, err
		}
	} else if explicit || !errors.Is(err, os.ErrNotExist) {
		return cfg, err
	} else {
		cfg.Port = 6004
	}
	if err := cfg.checkEnvironment(rdpenv.Dev, port); err != nil {
		return cfg, err
	}
	if (cfg.RequireIdentity || cfg.DatabaseMove != nil || len(cfg.DatabaseAliases) > 0) && !cfg.AutoRegister {
		return cfg, errors.New("database identity management requires auto_register")
	}
	if len(cfg.AgentTerminals) > 0 && !cfg.RDP {
		return cfg, errors.New("rdp_agent requires rdp_dvc")
	}
	for id, a := range cfg.DatabaseAliases {
		if !databaseID.MatchString(id) || !databaseID.MatchString(a.Primary) || !databaseID.MatchString(a.Alternate) || a.Primary == a.Alternate || a.Generation < 1 {
			return cfg, errors.New("invalid database_aliases")
		}
	}
	if port != 0 {
		cfg.Port = port
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return cfg, errors.New("invalid port")
	}
	if cfg.debugPort < 0 || cfg.debugPort > 65535 || cfg.debugPort == cfg.Port {
		return cfg, errors.New("invalid debug-dbgs-port")
	}
	if httpName != "" && !validChannel.MatchString(httpName) {
		return cfg, errors.New("invalid HTTP channel")
	}
	cfg.httpChannel = httpName
	if fileName != "" {
		cfg.Channels = []string{fileName}
	} else if root != "" && len(cfg.Channels) == 0 && !explicit {
		cfg.Channels = []string{"rdp"}
	}
	if root == "" {
		root = filepath.Join(filepath.Dir(config), "exchange")
	}
	cfg.exchange = root
	for _, name := range cfg.DiscoveryChannels {
		if !validChannel.MatchString(name) && !(name == "*" && len(cfg.DiscoveryChannels) == 1) {
			return cfg, errors.New("invalid mcp_discovery_channels")
		}
	}
	seen := map[string]bool{}
	for _, name := range cfg.Channels {
		normalized := strings.ToLower(name)
		if !validChannel.MatchString(name) || !filepath.IsLocal(name) || seen[normalized] || httpName != "" && strings.EqualFold(name, httpName) {
			return cfg, fmt.Errorf("invalid or conflicting file channel %q", name)
		}
		seen[normalized] = true
	}
	if err := cfg.validateDebugHTTPChannels(); err != nil {
		return cfg, err
	}
	if err := cfg.validateDebugDVCChannels(); err != nil {
		return cfg, err
	}
	if err := cfg.validateDebugFileChannels(); err != nil {
		return cfg, err
	}
	for name, entry := range cfg.DebugLocalChannels {
		if !cfg.AutoRegister || len(cfg.DebugLocalChannels) > maxBindings || !validChannel.MatchString(name) || !databaseID.MatchString(entry.DatabaseID) || !dvcUUID(entry.InfobaseID) {
			return cfg, errors.New("debug_local_channels requires auto_register, channel, database_id and infobase_id")
		}
	}
	cfg.fileDebugEndpoints = make(map[string]fileDebugEndpoint, len(cfg.DebugFileEndpoints))
	for name, address := range cfg.DebugFileEndpoints {
		if !validChannel.MatchString(name) {
			return cfg, fmt.Errorf("invalid debug file channel %q", name)
		}
		endpoint, err := parseFileDebugEndpoint(address)
		if err != nil {
			return cfg, fmt.Errorf("dbgs for file channel %q: %w", name, err)
		}
		cfg.fileDebugEndpoints[name] = endpoint
	}
	if journalPath == "" {
		dir := os.Getenv("OPERATION_JOURNAL_DIR")
		if dir == "" {
			local, err := os.UserCacheDir()
			if err != nil {
				return cfg, err
			}
			dir = filepath.Join(local, "1C-MCP-Toolkit", "journal", strconv.Itoa(cfg.Port))
		}
		journalPath = filepath.Join(dir, "operations.sqlite3")
	}
	cfg.journal = journalPath
	return cfg, nil
}
