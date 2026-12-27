package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestDebugHTTPChannelSettings(t *testing.T) {
	if err := (settings{}).validateDebugHTTPChannels(); err != nil {
		t.Fatal(err)
	}
	entry := httpDebugConfig{DatabaseID: strings.Repeat("a", 64), Port: 1, InfobaseID: "a1234567-89ab-4cde-8fab-0123456789ab"}
	other := entry
	other.Port = 65535
	cfg := settings{AutoRegister: true, Port: 6004, debugPort: 1550, httpChannel: "qa",
		DebugFileChannels: []string{"qa"}, DebugHTTPChannels: map[string]httpDebugConfig{"qa": entry, "copy": other}}
	if err := cfg.validateDebugHTTPChannels(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "NUL", "*", "../qa", "qa ", "Qa", strings.Repeat("a", 65)} {
		bad := cfg
		bad.httpChannel, bad.DebugFileChannels = "", nil
		bad.DebugHTTPChannels = map[string]httpDebugConfig{"qa": entry, name: other}
		if bad.validateDebugHTTPChannels() == nil {
			t.Errorf("accepted channel %q", name)
		}
	}
	for i, mutate := range []func(*settings){
		func(c *settings) { c.AutoRegister = false },
		func(c *settings) { c.httpChannel = "QA" },
		func(c *settings) { c.Channels = []string{"Copy"} },
		func(c *settings) { c.DebugFileChannels = []string{"QA"} },
		func(c *settings) {
			c.DebugHTTPChannels = map[string]httpDebugConfig{}
			for i := 0; i <= maxBindings; i++ {
				v := entry
				v.Port = 1 + i
				c.DebugHTTPChannels[fmt.Sprint(i)] = v
			}
		},
	} {
		bad := cfg
		mutate(&bad)
		if bad.validateDebugHTTPChannels() == nil {
			t.Errorf("accepted invalid registration settings in case %d", i)
		}
	}
	for _, port := range []int{-1, 0, 65536, cfg.Port, cfg.debugPort, other.Port} {
		bad := entry
		bad.Port = port
		cfg.DebugHTTPChannels["qa"] = bad
		if cfg.validateDebugHTTPChannels() == nil {
			t.Errorf("accepted port %d", port)
		}
	}
	for _, id := range []string{"", entry.DatabaseID[1:], entry.DatabaseID + "0", strings.ToUpper(entry.DatabaseID), strings.Repeat("z", 64)} {
		bad := entry
		bad.DatabaseID = id
		cfg.DebugHTTPChannels["qa"] = bad
		if cfg.validateDebugHTTPChannels() == nil {
			t.Errorf("accepted database_id %q", id)
		}
	}
	for _, id := range []string{"", uuid.Nil.String(), "bad", "{" + entry.InfobaseID + "}", strings.ToUpper(entry.InfobaseID)} {
		bad := entry
		bad.InfobaseID = id
		cfg.DebugHTTPChannels["qa"] = bad
		if cfg.validateDebugHTTPChannels() == nil {
			t.Errorf("accepted infobase_id %q", id)
		}
	}
}

func TestDebugHTTPChannelSettingsPortOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	raw := fmt.Sprintf(`{"port":6004,"auto_register":true,"debug_http_channels":{"qa":{"database_id":%q,"port":1551,"infobase_id":%q}}}`,
		strings.Repeat("a", 64), uuid.NewString())
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	args, flags := os.Args, flag.CommandLine
	defer func() { os.Args, flag.CommandLine = args, flags }()
	for _, override := range []string{"-port=1550", "-port=1551", "-debug-dbgs-port=1551"} {
		os.Args = []string{args[0], "-config", path, override}
		flag.CommandLine = flag.NewFlagSet(args[0], flag.ContinueOnError)
		_, err := readSettings()
		if (err == nil) != (override == "-port=1550") {
			t.Errorf("unexpected validation result for %s: %v", override, err)
		}
	}
}

func TestDebugHTTPChannelSettingsRewrite(t *testing.T) {
	x, _ := removalFixture(t)
	entry := httpDebugConfig{DatabaseID: strings.Repeat("b", 64), Port: 1551, InfobaseID: uuid.NewString()}
	raw := []byte(fmt.Sprintf(`{"channels":["alpha"],"auto_register":true,"debug_http_channels":{"qa":{"database_id":%q,"port":1551,"infobase_id":%q}}}`,
		entry.DatabaseID, entry.InfobaseID))
	next, err := x.rewrite("alpha", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(x.cfg.configPath, next, 0600); err != nil {
		t.Fatal(err)
	}
	if err := saveMonitorPassword(x.cfg.configPath, "test-hash"); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(x.cfg.configPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg settings
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Channels) != 0 || cfg.DebugHTTPChannels["qa"] != entry || cfg.validateDebugHTTPChannels() != nil {
		t.Fatal("debug_http_channels not preserved")
	}
}
