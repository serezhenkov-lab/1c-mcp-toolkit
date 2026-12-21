package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDiscoveryScope(t *testing.T) {
	db := strings.Repeat("a", 64)
	now := time.Now()
	file, http := newLane("100"), newLane("101")
	file.fileChannel = true
	file.registration.channelBinding = channelBinding{name: "100", file: true, database: db}
	http.registration.channelBinding = channelBinding{name: "101", dynamic: true, database: db}
	id, attempt := uuid.NewString(), uuid.NewString()
	http.registration.touch(id, attempt, now)
	http.lastSeen = now
	http.connection = object{"base": "secret"}
	http.active = &job{id: "private_command", tool: "execute_query", args: object{"query": "private_text"}}
	old := newLane("old")
	old.configuredHTTP = true
	blocked := newLane("blocked")
	blocked.fileChannel = true
	blocked.registration.database = strings.Repeat("b", 64)
	d := &channelDirectory{router: &sync.Mutex{}, lanes: map[string]*lane{
		"101": http, "100": file, "ghost": newLane("ghost"), "old": old, "blocked": blocked,
	}}
	if d.list(file)["channel_count"] != 1 || d.list(d.lanes["ghost"])["channel_count"] != 0 {
		t.Fatal("default visibility")
	}
	d.scope = []string{}
	if d.list(file)["channel_count"] != 0 {
		t.Fatal("empty scope")
	}
	d.scope = []string{"100", "101", "old", "ghost", "unused", "100"}
	list := d.list(file)
	groups := list["groups"].([]object)
	unknown := list["ungrouped"].([]object)
	if list["channel_count"] != 3 || len(groups) != 1 || groups[0]["database_id"] != db || len(unknown) != 1 || unknown[0]["session_count"] != nil {
		t.Fatal(list)
	}
	rows := groups[0]["channels"].([]object)
	if len(rows) != 2 || rows[0]["name"] != "100" || rows[0]["dynamic"] != false || rows[1]["name"] != "101" || rows[1]["dynamic"] != true || rows[1]["session_count"] != 1 {
		t.Fatal(rows)
	}
	raw, _ := json.Marshal(list)
	for _, s := range []string{"secret", "blocked", "ghost", "unused", "private", id, attempt, blocked.registration.database, "execute_query", "instances", "connection\""} {
		if strings.Contains(string(raw), s) {
			t.Fatal("exposed", s)
		}
	}
	http.registration.forms[id] = formConnection{seen: now.Add(-registrationTTL)}
	if d.list(file)["channel_count"] != 2 {
		t.Fatal("expired dynamic channel")
	}
	d.scope = []string{"*"}
	if d.list(file)["channel_count"] != 3 {
		t.Fatal("all registered")
	}
	if http.active.id != "private_command" || http.active.dispatched || file.active != nil {
		t.Fatal("discovery changed command routing")
	}
}

func TestDiscoveryForms(t *testing.T) {
	l := newLane("100")
	l.fileChannel = true
	now := time.Now()
	session := uuid.NewString()
	l.directory = filepath.Join("missing", session)
	l.presence = presenceSnapshot{session, map[string]formObservation{}}
	for i, state := range []string{"busy", "awaiting_approval", "waiting_executor"} {
		id := uuid.NewString()
		f := formObservation{formSignal: formSignal{Instance: id, Build: "26.D20.T41", Version: 1, Capabilities: []string{"presence", "leaked_parameter"}, State: state}, seen: now}
		if i == 2 {
			f.seen = now.Add(-presenceTTL)
			f.Connection = object{"base": "expired_name"}
		}
		l.presence.forms[id] = f
	}
	s := l.channelStatus()
	if s["session_count"] != 2 || len(s["instances"].([]object)) != 3 || !slices.Contains(s["warnings"].([]string), "duplicate_instances") || s["readiness"] != "unknown" {
		t.Fatal(s)
	}
	raw, _ := json.Marshal(s)
	if strings.Contains(string(raw), "leaked_parameter") || strings.Contains(string(raw), "expired_name") {
		t.Fatal("untrusted or stale details")
	}
	l.directory = filepath.Join("missing", uuid.NewString())
	if r := l.channelStatus(); r["session_count"] != nil || len(r["instances"].([]object)) != 0 {
		t.Fatal("old generation", r)
	}
}

func TestDiscoveryHTTP(t *testing.T) {
	l := newLane("demo")
	l.legacy()
	id, attempt := uuid.NewString(), uuid.NewString()
	send := func(raw string) object {
		l.connectionHeader(base64.StdEncoding.EncodeToString([]byte(raw)), id, attempt)
		return l.channelStatus()
	}
	legacy := send(`{"enabled":false}`)
	if legacy["readiness"] != "ready" || legacy["session_count"] != nil || legacy["presence"].(object)["state"] != "unknown" {
		t.Fatal(legacy)
	}
	l.registration.database = strings.Repeat("a", 64)
	l.registration.touch(id, attempt, time.Now())
	s := send(`{"enabled":true,"platform_version":"8.3.27","approval_mode":"ask","base":"allowed","user":"private","version":1,"build":"26.D21.A01","capabilities":["registration","connection_diagnostics","private"]}`)
	if s["connection"].(object)["base"] != "allowed" || s["instances"].([]object)[0]["compatibility"] != "compatible" {
		t.Fatal(s)
	}
	if raw, _ := json.Marshal(s); strings.Contains(string(raw), "private") {
		t.Fatal("untrusted field")
	}
	s = send(`{"enabled":false,"base":"allowed","version":2,"build":"26.D21.A01"}`)
	if !slices.Contains(s["warnings"].([]string), "unsupported_protocol") {
		t.Fatal(s)
	}
	if raw, _ := json.Marshal(s); strings.Contains(string(raw), "allowed") {
		t.Fatal("disabled data retained")
	}
	s = send(`{"enabled":false}`)
	if s["instances"].([]object)[0]["compatibility"] != "unknown" || !slices.Contains(s["warnings"].([]string), "compatibility_unknown") {
		t.Fatal(s)
	}
}

func TestDiscoverySwitch(t *testing.T) {
	r := testRegistry(t, t.TempDir(), nil)
	db, instance := strings.Repeat("a", 64), uuid.NewString()
	bind := func(name string) string {
		t.Helper()
		attempt := uuid.NewString()
		if _, reason := r.bind(name, db, instance, attempt, false, time.Now()); reason != "" {
			t.Fatal(reason)
		}
		return attempt
	}
	first := bind("100")
	old := r.lanes["100"]
	old.configuredHTTP = true
	d := &channelDirectory{router: r.router, lanes: r.lanes, scope: []string{"100", "101"}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	server, err := toolServer(old, nil, nil, d).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "switch", Version: "1"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name string) object {
		t.Helper()
		response, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: object{}})
		if err != nil {
			t.Fatal(err)
		}
		return response.StructuredContent.(object)["result"].(object)
	}
	if call("list_channels")["channel_count"] != float64(1) {
		t.Fatal("unregistered 101")
	}
	req := httptest.NewRequest("POST", "/1c/disconnect?channel=100", nil)
	req.Header.Set("X-Toolkit-Instance", instance)
	req.Header.Set("X-Toolkit-Attempt", first)
	r.disconnect(httptest.NewRecorder(), req)
	bind("101")
	list := call("list_channels")
	groups := list["groups"].([]any)
	if len(groups) != 1 || groups[0].(object)["database_id"] != db || list["channel_count"] != float64(2) {
		t.Fatal(list)
	}
	rows := groups[0].(object)["channels"].([]any)
	if len(rows) != 2 || rows[0].(object)["name"] != "100" || rows[0].(object)["session_count"] != float64(0) ||
		rows[1].(object)["name"] != "101" || rows[1].(object)["session_count"] != float64(1) {
		t.Fatal(rows)
	}
	if status := call("get_channel_status"); status["channel"] != "100" || status["session_count"] != float64(0) {
		t.Fatal(status)
	}
}

func TestDiscoveryMCPWithoutDisk(t *testing.T) {
	a, b := newLane("100"), newLane("101")
	a.fileChannel = true
	a.diag.ioSince = time.Now().Add(-time.Minute)
	b.configuredHTTP = true
	d := &channelDirectory{router: &sync.Mutex{}, scope: []string{"*"}, lanes: map[string]*lane{"100": a, "101": b}}
	a.owner.Lock()
	defer a.owner.Unlock()
	for _, l := range []*lane{a, b} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		ct, st := mcp.NewInMemoryTransports()
		srv, err := toolServer(l, nil, nil, d).Connect(ctx, st, nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "discovery", Version: "1"}, nil)
		session, err := client.Connect(ctx, ct, nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		names, err := session.ListTools(ctx, nil)
		want := 2
		if l.fileChannel {
			want++
		}
		if err != nil || len(names.Tools) != want {
			cancel()
			t.Fatal(names, err)
		}
		for _, tool := range names.Tools {
			if !discoveryTool(tool.Name) {
				t.Fatal(tool.Name)
			}
			for _, args := range []object{{}, {"channel": "other"}} {
				response, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool.Name, Arguments: args})
				if err != nil {
					cancel()
					t.Fatal(err)
				}
				result := response.StructuredContent.(object)["result"].(object)
				if len(args) != 0 {
					if result["error"] != "invalid_params" {
						t.Fatal(result)
					}
				} else if tool.Name == "request_clock_probe" {
					if !l.fileChannel || result["error"] != "no_fresh_instance" {
						t.Fatal(result)
					}
				} else if tool.Name == "list_channels" {
					if result["channel_count"] != float64(2) {
						t.Fatal(result)
					}
				} else if result["channel"] != l.name || l == a && result["admission"] != "checking" {
					t.Fatal(result)
				}
			}
		}
		session.Close()
		srv.Close()
		cancel()
		if l.active != nil || l.control != nil || len(l.slot) != 0 || len(l.diag.waiters) != 0 {
			t.Fatal("unexpected work")
		}
	}
}
