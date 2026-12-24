package main

import (
	"encoding/json"
	"github.com/google/uuid"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func removalFixture(t *testing.T) (*channelRemoval, *lane) {
	root, l, j := localFixture(t)
	l.fileChannel = true
	if err := l.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	raw := []byte("\xef\xbb\xbf" + `{"channels":["alpha"],"port":6004,"unknown":{"large":9007199254740993}}`)
	cfg := defaultSettings()
	cfg.Channels = []string{"alpha"}
	cfg.configPath = filepath.Join(root, "config.json")
	cfg.configDigest = digest(raw)
	cfg.exchange = root
	if err := os.WriteFile(cfg.configPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	x, err := openRemoval(cfg, j, nil, new(sync.Mutex), map[string]*lane{"alpha": l}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return x, l
}
func TestDeleteWithLabelAndDebugSettings(t *testing.T) {
	x, l := removalFixture(t)
	raw := []byte(`{"channels":["alpha","beta"],"debug_file_aliases":{"alpha":"same","beta":"same"},"debug_file_endpoints":{"alpha":"http://demo:1550","beta":"http://demo:1550"},"monitor":{"labels":{"alpha":{"project":"demo","title":"First"},"beta":{"project":"demo","title":"Second"}},"custom":9007199254740993}}`)
	if err := json.Unmarshal(raw, &x.cfg); err != nil {
		t.Fatal(err)
	}
	x.version = digest(raw)
	if err := os.WriteFile(x.cfg.configPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	scope := map[string]channelInfo{"alpha": {}, "beta": {}}
	x.monitor = &proxyMonitor{history: testHistory(t, scope), channels: scope, labels: x.cfg.Monitor.Labels}
	if got := x.startLocked(l, x.version)(); got != "deleted" {
		t.Fatal(got)
	}
	out, err := os.ReadFile(x.cfg.configPath)
	var next settings
	if err != nil || json.Unmarshal(out, &next) != nil || len(next.Channels) != 1 || next.Channels[0] != "beta" || len(next.Monitor.Labels) != 1 || next.Monitor.Labels["beta"].Title != "Second" || !strings.Contains(string(out), "9007199254740993") {
		t.Fatal(string(out))
	}
	if len(next.DebugFileAliases) != 1 || next.DebugFileAliases["beta"] != "same" ||
		len(next.DebugFileEndpoints) != 1 || next.DebugFileEndpoints["beta"] != "http://demo:1550" {
		t.Fatal("incorrect debug settings", string(out))
	}
	if _, ok := x.monitor.labels["alpha"]; ok {
		t.Fatal("stale label")
	}
}

func TestOperatorDelete(t *testing.T) {
	x, l := removalFixture(t)
	x.cfg.fileOverride = true
	if x.reasonLocked(l) != "not_configured" {
		t.Fatal()
	}
	x.cfg.fileOverride = false
	x.cfg.debugFile = true
	x.cfg.DebugFileAliases = map[string]string{"alpha": "demo"}
	x.cfg.DebugFileEndpoints = map[string]string{"alpha": "http://demo:1550"}
	l.debugger = &fileDebugger{lane: l, dir: "active"}
	if x.reasonLocked(l) != "service_dependency" {
		t.Fatal("active debugger")
	}
	l.debugger.dir = ""
	if x.reasonLocked(l) != "" {
		t.Fatal("idle debugger")
	}
	x.cfg.Monitor.Labels = map[string]channelInfo{"alpha": {}}
	if x.reasonLocked(l) != "" {
		t.Fatal()
	}
	x.cfg.Monitor.Labels = nil
	x.cfg.DiscoveryChannels = []string{"alpha"}
	if x.reasonLocked(l) != "mcp_discovery_channels" {
		t.Fatal()
	}
	x.cfg.DiscoveryChannels = nil
	l.registration.touch("instance", "attempt", time.Now())
	if x.reasonLocked(l) != "connected" {
		t.Fatal()
	}
	clear(l.registration.forms)
	l.registration.dynamic = true
	if x.reasonLocked(l) != "not_configured" {
		t.Fatal()
	}
	l.registration.dynamic = false
	raw, _ := os.ReadFile(x.cfg.configPath)
	x.cfg.implicitDefault = true
	if _, err := x.rewrite(l.name, raw); err == nil {
		t.Fatal("implicit default")
	}
	x.cfg.implicitDefault = false
	if err := os.Chmod(x.cfg.configPath, 0400); err != nil {
		t.Fatal(err)
	}
	if got := x.startLocked(l, x.version)(); got != "write_denied" || l.retired {
		t.Fatal(got)
	}
	if err := os.Chmod(x.cfg.configPath, 0600); err != nil {
		t.Fatal(err)
	}
	if got := x.startLocked(l, x.version)(); got != "deleted" {
		t.Fatal(got)
	}
	out, _ := os.ReadFile(x.cfg.configPath)
	var cfg settings
	if json.Unmarshal(out[3:], &cfg) != nil || len(cfg.Channels) != 0 || !strings.Contains(string(out), "9007199254740993") || !l.retired || x.lanes["alpha"] != nil {
		t.Fatal(string(out))
	}
	if !x.denied("alpha", httptest.NewRequest("GET", "/mcp", nil)) {
		t.Fatal("route restored")
	}
	cfg.configPath = x.cfg.configPath
	cfg.configDigest = digest(out)
	y, err := openRemoval(cfg, x.j, nil, x.router, x.lanes, nil)
	if err != nil || !y.removed["alpha"] {
		t.Fatal(err)
	}
	cfg.AutoRegister = true
	r, err := openRegistry(t.Context(), cfg, x.j, nil, x.router, x.lanes, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	b, reason := r.bind("alpha", strings.Repeat("a", 64), uuid.NewString(), uuid.NewString(), false, time.Now())
	if reason != "" || !b.dynamic || y.denied("alpha", httptest.NewRequest("GET", "/mcp", nil)) {
		t.Fatal(reason, b)
	}
}
func TestOperatorDeleteRecovery(t *testing.T) {
	for _, mode := range []string{"before", "after", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			x, l := removalFixture(t)
			cfg := x.cfg
			db := x.j.db
			raw, _ := os.ReadFile(cfg.configPath)
			next, err := x.rewrite(l.name, raw)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec("INSERT INTO channel_binding VALUES('alpha',?,1,0)", strings.Repeat("b", 64)); err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec("INSERT INTO channel_removal VALUES(1,?,?,?,?)", l.name, x.pathKey(), digest(raw), digest(next)); err != nil {
				t.Fatal(err)
			}
			if mode != "before" {
				if mode == "foreign" {
					next = append(next, ' ')
				}
				if err = replaceSettings(cfg.configPath, raw, next); err != nil {
					t.Fatal(err)
				}
				cfg.configDigest = digest(next)
				cfg.Channels = nil
			}
			for range 2 {
				_, err = openRemoval(cfg, x.j, nil, x.router, x.lanes, nil)
				if (err != nil) != (mode == "foreign") {
					t.Fatal(err)
				}
			}
			var n int
			if err = db.QueryRow("SELECT count(*) FROM channel_binding").Scan(&n); err != nil || (n == 0) != (mode == "after") {
				t.Fatal(n, err)
			}
		})
	}
}
