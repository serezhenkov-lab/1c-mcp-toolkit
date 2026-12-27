package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDebugFileChannelSettings(t *testing.T) {
	cfg := settings{AutoRegister: true, Channels: []string{"alpha"}}
	for _, names := range [][]string{{""}, {"NUL"}, {"../file"}, {"*"}, {"a", "A"}, {"Alpha"}, {strings.Repeat("a", 65)}} {
		cfg.DebugFileChannels = names
		if cfg.validateDebugFileChannels() == nil {
			t.Fatalf("accepted %v", names)
		}
	}
	cfg.DebugFileChannels = []string{"qa"}
	cfg.AutoRegister = false
	if cfg.validateDebugFileChannels() == nil {
		t.Fatal("missing auto_register")
	}
	cfg.AutoRegister = true
	if err := cfg.validateDebugFileChannels(); err != nil {
		t.Fatal(err)
	}
	l := newLane("qa")
	l.fileChannel = true
	if cfg.newFileDebugger(l, cfg.DebugFileChannels) != nil {
		t.Fatal("enabled without -debug-file")
	}
	cfg.debugFile = true
	if cfg.newFileDebugger(l, cfg.DebugFileChannels) == nil {
		t.Fatal("missing named debugger")
	}
	l.fileChannel = false
	if cfg.newFileDebugger(l, cfg.DebugFileChannels) != nil {
		t.Fatal("debugger on HTTP")
	}
	l = newLane("alpha")
	l.fileChannel = true
	if cfg.newFileDebugger(l, cfg.Channels) == nil || cfg.newFileDebugger(l, cfg.DebugFileChannels) != nil {
		t.Fatal("static permission leaked to a replacement dynamic lane")
	}
}

func TestDebugFileChannelSettingsRewrite(t *testing.T) {
	x, l := removalFixture(t)
	raw := []byte(`{"channels":["alpha"],"auto_register":true,"debug_file_channels":["qa"],"debug_file_aliases":{"qa":"copy"}}`)
	if err := json.Unmarshal(raw, &x.cfg); err != nil {
		t.Fatal(err)
	}
	x.version = digest(raw)
	if err := os.WriteFile(x.cfg.configPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	x.registry = &channelRegistry{configuredFiles: map[string]*lane{l.name: l}}
	if got := x.startLocked(l, x.version)(); got != "deleted" {
		t.Fatal(got)
	}
	if x.registry.configuredFiles[l.name] != nil {
		t.Fatal("retired lane still configured")
	}
	if err := saveMonitorPassword(x.cfg.configPath, "test-hash"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(x.cfg.configPath)
	var next settings
	if err != nil || json.Unmarshal(raw, &next) != nil || next.validateDebugFileChannels() != nil ||
		len(next.Channels) != 0 || !slices.Equal(next.DebugFileChannels, []string{"qa"}) || next.DebugFileAliases["qa"] != "copy" {
		t.Fatal("debug_file_channels not preserved")
	}
}

func TestDynamicFileDebuggerHandoff(t *testing.T) {
	store, err := openProfiles(t.TempDir(), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()
	reg, h := openUnifiedStand(t, t.TempDir())
	m := testHello()
	endpoint := fileDebugEndpoint{host: "dbgs.local", port: 1550}
	reg.cfg.debugFile = true
	reg.cfg.fileProfiles = store
	reg.cfg.DebugFileChannels = []string{m.Channel}
	reg.cfg.DebugFileAliases = map[string]string{m.Channel: "copy", "other": "copy"}
	reg.cfg.fileDebugEndpoints = map[string]fileDebugEndpoint{m.Channel: endpoint, "other": endpoint}
	if _, why := reg.bind("other", strings.Repeat("b", 64), uuid.NewString(), uuid.NewString(), true, time.Now()); why != "" {
		t.Fatal(why)
	}
	if reg.lanes["other"].debugger != nil {
		t.Fatal("alias and address granted debugging")
	}
	file := func() *lane {
		t.Helper()
		m.Attempt = uuid.NewString()
		if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, true, time.Now()); why != "" {
			t.Fatal(why)
		}
		l := reg.lanes[m.Channel]
		if d := l.debugger; d == nil || d.lane != l || d.profiles != store || d.alias != "copy" || d.endpoint != endpoint || d.onTimeout == nil {
			t.Fatal("file debugger does not match startup configuration")
		}
		return l
	}
	l := file()
	local := channelMCPHandler(func(*http.Request) *mcp.Server {
		return toolServerWithDebugger(l, reg.j, h.index, nil, l.debugger)
	})
	server := httptest.NewServer(channelConnector{registry: reg, protected: h, local: local})
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	url := server.URL + "/mcp?channel=" + m.Channel
	connect := func(token string, sse bool) *mcp.ClientSession {
		t.Helper()
		hc := &http.Client{}
		if token != "" {
			hc.Transport = dvcAuth{token}
		}
		var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: url, HTTPClient: hc}
		if sse {
			tr = &mcp.SSEClientTransport{Endpoint: url, HTTPClient: hc}
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "debug-test", Version: "1"}, nil)
		session, err := client.Connect(ctx, tr, nil)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	check := func(s *mcp.ClientSession) {
		t.Helper()
		list, err := s.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		catalogRoute(t, list.Tools, h.index, routeFile, true)
		debugSSECall(t, s, "debug_measure_list", object{}, true)
	}
	original := connect("", true)
	defer original.Close()
	check(original)
	if why := reg.leave(m.Channel, m.Instance, m.Attempt, reg.receipt(m.Channel, m.Instance, m.Attempt), true); why != "released" {
		t.Fatal(why)
	}
	m.Attempt = uuid.NewString()
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	token := h.routes[m.Channel].token
	remote := connect(token, true)
	defer remote.Close()
	list, err := remote.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	catalogRoute(t, list.Tools, h.index, routeDVC, false)
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
	if _, why := reg.bind(m.Channel, strings.Repeat("c", 64), m.Instance, uuid.NewString(), true, time.Now()); why == "" {
		t.Fatal("foreign database took over")
	}
	file()
	for _, s := range []*mcp.ClientSession{original, remote} {
		if out := catalogCall(t, s, "debug_measure_list", object{}); out["error"] != "consumer_changed" {
			t.Fatal("stale owner", out)
		}
	}
	for _, sse := range []bool{false, true} {
		s := connect(token, sse)
		defer s.Close()
		check(s)
	}
	dispatchCount(t, reg.j, "SELECT count(*) FROM file_dispatch", 0)
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
}
