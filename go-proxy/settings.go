package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var validChannel = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")

type settings struct {
	Port              int               `json:"port"`
	Channels          []string          `json:"channels"`
	DebugFileAliases  map[string]string `json:"debug_file_aliases,omitempty"`
	debugPort         int
	debugFile         bool
	exchange, journal string
}

func readSettings() (settings, error) {
	var cfg settings
	var config, root, journalPath, httpName, fileName string
	var port int
	flag.StringVar(&config, "config", "", "config.json (default: beside the executable)")
	flag.IntVar(&port, "port", 0, "override loopback port")
	flag.StringVar(&httpName, "http-channel", "", "legacy HTTP channel name")
	flag.StringVar(&fileName, "file-channel", "", "override configured file channels with one channel")
	flag.StringVar(&root, "exchange", "", "file exchange root (default: exchange beside config)")
	flag.StringVar(&journalPath, "journal-copy", "", "path to operations.sqlite3")
	flag.IntVar(&cfg.debugPort, "debug-dbgs-port", 0, "enable experimental /debug/mcp for a local dbgs port")
	flag.BoolVar(&cfg.debugFile, "debug-file", false, "enable debug tools on configured file channels")
	flag.Parse()
	exe, err := os.Executable()
	if err != nil {
		return cfg, err
	}
	explicit := config != ""
	if !explicit {
		config = filepath.Join(filepath.Dir(exe), "config.json")
	}
	raw, err := os.ReadFile(config)
	if err == nil {
		if err = json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}), &cfg); err != nil {
			return cfg, err
		}
	} else if explicit || !errors.Is(err, os.ErrNotExist) {
		return cfg, err
	} else {
		cfg.Port = 6004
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
	if fileName != "" {
		cfg.Channels = []string{fileName}
	} else if root != "" && len(cfg.Channels) == 0 && !explicit {
		cfg.Channels = []string{"rdp"}
	}
	if root == "" {
		root = filepath.Join(filepath.Dir(config), "exchange")
	}
	cfg.exchange = root
	seen := map[string]bool{}
	for _, name := range cfg.Channels {
		normalized := strings.ToLower(name)
		if !validChannel.MatchString(name) || !filepath.IsLocal(name) || seen[normalized] || httpName != "" && strings.EqualFold(name, httpName) {
			return cfg, fmt.Errorf("invalid or conflicting file channel %q", name)
		}
		seen[normalized] = true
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
