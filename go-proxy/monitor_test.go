package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testHistory(t *testing.T, scope map[string]channelInfo) *callHistory {
	t.Helper()
	h := openHistory(filepath.Join(t.TempDir(), "calls.sqlite3"), scope, defaultLimits)
	t.Cleanup(h.close)
	if h.db == nil || h.gapTime() != nil {
		t.Fatal("history unavailable")
	}
	return h
}
func readMonitor(t *testing.T, h *callHistory, path string, params url.Values) object {
	t.Helper()
	v, status := h.read(t.Context(), "/ui/"+path, params)
	if status != 200 {
		t.Fatal(path, status)
	}
	return v
}
func TestMonitorDefaults(t *testing.T) {
	for _, tc := range []struct {
		config  string
		enabled bool
		count   int
	}{
		{`{}`, true, 0},
		{`{"channels":["a"]}`, true, 1},
		{`{"channels":["a"],"monitor":{}}`, true, 1},
		{`{"channels":["a","b"],"monitor":{"channels":{"a":{}}}}`, true, 1},
		{`{"channels":["a"],"monitor":{"channels":{}}}`, true, 0},
		{`{"channels":["a"],"monitor":{"enabled":false}}`, false, 1},
	} {
		cfg := defaultSettings()
		if err := json.Unmarshal([]byte(tc.config), &cfg); err != nil {
			t.Fatal(err)
		}
		scope, err := monitorChannels(cfg)
		if err != nil || cfg.Monitor.Enabled != tc.enabled || len(scope) != tc.count {
			t.Fatalf("config %s: %v, %v, %v", tc.config, cfg.Monitor.Enabled, scope, err)
		}
	}
	cfg := defaultSettings()
	cfg.httpChannel = "local-http"
	scope, err := monitorChannels(cfg)
	if err != nil || scope["local-http"].Connection != "http" {
		t.Fatal(scope, err)
	}
}

func TestMonitorLabelsIndependentOfVisibility(t *testing.T) {
	cfg := defaultSettings()
	cfg.Channels = []string{"a"}
	cfg.AutoRegister = true
	label := channelInfo{Project: "123", Ticket: 123, Purpose: "Тестовая", Connection: "rdp"}
	cfg.Monitor.Labels = map[string]channelInfo{"a": label, "b": label, "c": label, "hidden": label}
	scope, err := monitorChannels(cfg)
	if err != nil || len(scope) != 1 || scope["a"] != label {
		t.Fatal(scope, err)
	}
	m := &proxyMonitor{channels: scope, history: testHistory(t, scope), labels: cfg.Monitor.Labels}
	m.includeChannel("b", true)
	m.includeChannel("c", false)
	m.includeChannel("b-2", true)
	if m.visible()["b"] != label || m.visible()["c"].Connection != "http" || m.visible()["c"].Ticket != 123 ||
		m.visible()["b-2"].Project != "" || len(m.visible()) != 4 || len(scope) != 1 {
		t.Fatal(m.visible())
	}
	for _, allow := range []map[string]channelInfo{{}, {"a": {Project: "456", Details: true}}} {
		cfg.Monitor.Channels = allow
		scope, err = monitorChannels(cfg)
		if err != nil || len(scope) != len(allow) {
			t.Fatal(scope, err)
		}
		m = &proxyMonitor{channels: scope, labels: cfg.Monitor.Labels, explicitScope: true, history: testHistory(t, scope)}
		m.includeChannel("hidden", true)
		if len(m.visible()) != len(allow) {
			t.Fatal("a label expanded the allowlist")
		}
		if a, ok := scope["a"]; ok && (a.Project != "456" || a.Ticket != 0 || !a.Details) {
			t.Fatal(a)
		}
	}
	for _, bad := range []channelInfo{{Details: true}, {Project: "../"}, {Connection: "bad"}, {Ticket: -1}} {
		cfg.Monitor.Labels["hidden"] = bad
		if _, err := monitorChannels(cfg); err == nil {
			t.Fatal("invalid label accepted", bad)
		}
	}
}

func TestMonitorAccess(t *testing.T) {
	cfg := defaultSettings()
	if err := json.Unmarshal([]byte(`{"port":6004,"channels":["a"]}`), &cfg); err != nil || !cfg.Monitor.Enabled {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"monitor":{"enabled":true,"channels":{"a":{"project":"1","connection":"local"},"http-a":{"project":"1"},"b":{"project":"2"},"other":{}}}}`), &cfg); err != nil {
		t.Fatal(err)
	}
	scope, err := monitorChannels(cfg)
	if err != nil || len(scope) != 4 || scope["http-a"].Connection != "http" {
		t.Fatal(scope, err)
	}
	m := &proxyMonitor{host: "127.0.0.1:6004", channels: scope, history: testHistory(t, scope), lookup: func(name string) *lane { return nil }, usePassword: cfg.Monitor.UsePassword}
	code := " пароль 🔑 "
	req := func(method, path, origin, token string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, "http://"+m.host+"/ui"+path, strings.NewReader(code))
		r.Header.Set("Content-Type", "text/plain")
		r.Header.Set("Origin", origin)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		m.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal(path, w.Code, want)
		}
		return w.Body.String()
	}
	req("GET", "/channels", "", "", 200)
	req("GET", "/channels?channel=hidden", "", "", 404)
	req("GET", "/stats?inventory=1&channel=hidden", "", "", 404)
	req("GET", "/channels", "https://invalid.example", "", 403)
	req("POST", "/login", "http://"+m.host, "", 403)
	for _, host := range []string{m.host, "invalid.example"} {
		r := httptest.NewRequest("GET", "http://"+host+"/ui/channels", nil)
		if host == m.host {
			r.Header.Set("Sec-Fetch-Site", "same-site")
		}
		w := httptest.NewRecorder()
		m.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatal(w.Code)
		}
	}
	m.usePassword = true
	req("GET", "/stats?inventory=1", "", "", 503)
	for _, path := range []string{"/channels", "/log", "/stats", "/call?id=hidden", "/settings"} {
		req("GET", path, "", "", 503)
	}
	req("POST", "/login", "http://"+m.host, "", 503)
	m.password = parseMonitorPassword(hashMonitorPassword([]byte(code)))
	req("GET", "/stats?inventory=1", "", "", 401)
	for _, path := range []string{"/channels", "/log", "/stats", "/call?id=hidden", "/settings"} {
		req("GET", path, "", "", 401)
	}
	req("POST", "/login", "https://invalid.example", "", 403)
	password := code
	code = strings.TrimSpace(password)
	req("POST", "/login", "http://"+m.host, "", 403)
	code = strings.Repeat("x", maxMonitorPassword+1)
	req("POST", "/login", "http://"+m.host, "", 400)
	code = password
	req("POST", "/login", "http://"+m.host, "", 200)
	oldToken := m.token
	req("POST", "/login", "http://"+m.host, "", 200)
	req("GET", "/channels", "", oldToken, 401)
	req("GET", "/stats", "https://invalid.example", m.token, 403)
	req("GET", "/channels?channel=hidden", "", m.token, 404)
	req("GET", "/stats?inventory=1&channel=hidden", "", m.token, 404)
	req("GET", "/stats?inventory=1&channel=a", "", m.token, 200)
	req("GET", "/channels", "", m.token, 200)
	m.configPath = filepath.Join(t.TempDir(), "custom.json")
	data := req("GET", "/settings", "", m.token, 200)
	if !strings.Contains(data, "custom.json") || !strings.Contains(data, `"use_password":true`) || strings.Contains(data, "password_hash") || strings.Contains(data, m.token) {
		t.Fatal("unexpected settings response")
	}
	req("POST", "/settings", "", m.token, 405)
	req("POST", "/channels", "", m.token, 405)
	m.expires = time.Now().Add(-time.Second)
	req("GET", "/channels", "", m.token, 401)
	m.failures = 4
	code = "wrong"
	req("POST", "/login", "http://"+m.host, "", 403)
	req("POST", "/login", "http://"+m.host, "", 429)
	for _, path := range []string{"", "/app.css", "/app.js"} {
		if req("GET", path, "", "", 200) == "" {
			t.Fatal("empty UI")
		}
	}
	for _, item := range []struct {
		s      object
		signal string
	}{
		{object{}, "unknown"}, {object{"readiness": "stale"}, "stale"}, {object{"session_count": 2}, "duplicate"}, {object{"readiness": "ready", "connection": object{"base": "secret"}}, "ready"},
	} {
		r := channelView("http-a", scope["http-a"], item.s)
		if r["signal"] != item.signal || strings.Contains(fmt.Sprint(r), "secret") {
			t.Fatal(r)
		}
	}
}
func TestMonitorPasswordConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	raw := []byte("\xef\xbb\xbf" + `{"port":6004,"extra":9007199254740993,"monitor":{"enabled":false,"channels":{"a":{}},"other":true}}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	password := []byte("тестовый пароль")
	hash := hashMonitorPassword(password)
	if hash == hashMonitorPassword(password) {
		t.Fatal("salt reused")
	}
	for _, bad := range []string{"", "plaintext", hash[:len(hash)-1], strings.Replace(hash, "19456", "99999", 1), hash[:len(hash)-1] + "!"} {
		if parseMonitorPassword(bad) != nil {
			t.Fatal("accepted invalid hash")
		}
	}
	for _, secret := range [][]byte{password, []byte("другой пароль")} {
		if err := saveMonitorPassword(path, hashMonitorPassword(secret)); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil || bytes.Contains(raw, secret) || !bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) || !bytes.Contains(raw, []byte("9007199254740993")) || !bytes.Contains(raw, []byte(`"other": true`)) {
			t.Fatal("config preservation", err)
		}
		cfg := defaultSettings()
		if err = json.Unmarshal(raw[3:], &cfg); err != nil || cfg.Port != 6004 || cfg.Monitor.Enabled || !cfg.Monitor.UsePassword || len(cfg.Monitor.Channels) != 1 {
			t.Fatal("settings", err)
		}
		p := parseMonitorPassword(cfg.Monitor.PasswordHash)
		if p == nil || !p.matches(secret) || p.matches(password) != bytes.Equal(password, secret) {
			t.Fatal("password change")
		}
	}
}

func TestMonitorTransports(t *testing.T) {
	for _, transport := range []string{"SSE", "Streamable HTTP"} {
		t.Run(transport, func(t *testing.T) {
			l := newLane("a")
			l.fileChannel = true
			l.available.Store(true)
			scope := map[string]channelInfo{"a": {Project: "p", Details: true}}
			h := testHistory(t, scope)
			l.monitor = &proxyMonitor{history: h, channels: scope}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			j, err := openJournal(filepath.Join(t.TempDir(), "operations.sqlite3"))
			if err != nil {
				t.Fatal(err)
			}
			defer j.close()
			defs, err := loadCatalog()
			if err != nil {
				t.Fatal(err)
			}
			s := toolServer(l, j, defs, nil)
			get := func(*http.Request) *mcp.Server { return s }
			var handler http.Handler = mcp.NewStreamableHTTPHandler(get, &mcp.StreamableHTTPOptions{JSONResponse: true})
			if transport == "SSE" {
				handler = mcp.NewSSEHandler(get, nil)
			}
			server := httptest.NewServer(handler)
			defer server.Close()
			var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: server.URL}
			if transport == "SSE" {
				tr = &mcp.SSEClientTransport{Endpoint: server.URL}
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			session, err := client.Connect(ctx, tr, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if _, err = session.ListTools(ctx, nil); err != nil {
				t.Fatal(err)
			}
			invoke := func(name string, args object) object {
				t.Helper()
				res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
				if err != nil {
					t.Fatal(err)
				}
				return res.StructuredContent.(object)["result"].(object)
			}
			const secret = "SECRET_not_logged_473"
			invoke("get_channel_status", object{})
			invoke("list_channels", object{})
			invoke("execute_query", object{"query": "", "params": object{"s": secret}})
			go func() {
				for i := 0; i < 2; i++ {
					job, ok := l.poll(ctx, "")
					if !ok {
						return
					}
					if i == 1 {
						for k, event := range []string{"awaiting_approval", "running"} {
							l.finish(object{"success": true, "id": job["id"], "lifecycle_event": event, "lifecycle_seq": json.Number(fmt.Sprint(k + 1))}, "")
						}
					}
					l.finish(object{"success": i == 0, "id": job["id"], "data": []any{secret}, "error": secret}, "")
				}
			}()
			invoke("execute_query", object{"query": secret, "limit": 5})
			a := object{"code": secret, "request_id": secret, "wait_timeout_ms": 3000}
			op := invoke("execute_code_operation", a)
			if op["status"] != "failed" {
				t.Fatal("operation should have failed")
			}
			invoke("execute_code_operation", a)
			invoke("get_operation", object{"operation_id": op["operation_id"]})
			_, _ = session.CallTool(ctx, &mcp.CallToolParams{Name: secret, Arguments: object{}})
			var calls []callRecord
			for i := 0; i < 200; i++ {
				calls = readMonitor(t, h, "log", nil)["calls"].([]callRecord)
				if len(calls) == 8 && readMonitor(t, h, "log", url.Values{"outcome": {"active"}})["count"] == 0 {
					break
				}
				time.Sleep(time.Millisecond * 10)
			}
			if len(calls) != 8 {
				t.Fatalf("calls=%d", len(calls))
			}
			// Requests can have identical timestamps. Locate them by evidence, not position.
			seen := map[string]int{}
			var owner string
			for _, r := range calls {
				if r.Transport != transport {
					t.Fatal(r.Transport)
				}
				switch r.Tool {
				case "execute_code_operation", "get_operation":
					if r.Operation != op["operation_id"] || r.Outcome != "success" || r.OperationState != "failed" {
						t.Fatal(r)
					}
					if r.Job != "" {
						owner = r.ID
					}
				case "get_channel_status", "list_channels", "unknown_tool":
					if r.Job != "" {
						t.Fatal(r)
					}
				case "execute_query":
					if r.Reason == "invalid_params" && r.Job == "" {
						seen["invalid"]++
					} else if r.Job == "" || r.Outcome != "success" {
						t.Fatal(r)
					}
				}
				seen[r.Tool]++
			}
			if seen["unknown_tool"] != 1 || seen["invalid"] != 1 || seen["execute_query"] != 2 || seen["get_channel_status"] != 1 || seen["list_channels"] != 1 || seen["execute_code_operation"] != 2 || seen["get_operation"] != 1 {
				t.Fatal(seen)
			}
			card := readMonitor(t, h, "call", url.Values{"id": {owner}})
			if len(card["related"].([]string)) != 2 || card["call"].(callRecord).Times["approval"].IsZero() {
				t.Fatal(card)
			}
			raw, _ := os.ReadFile(dbFile(t, h))
			if len(raw) == 0 || bytes.Contains(raw, []byte(secret)) {
				t.Fatal("unsafe history")
			}
		})
	}
}
func dbFile(t *testing.T, h *callHistory) string {
	var path string
	if err := h.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	return path
}

func sampleCall(channel, state string, when time.Time, ms *int64) []callEvent {
	id := uuid.NewString()
	events := []callEvent{{ID: id, At: when, Channel: channel, Stage: "started", Tool: "execute_query"}}
	if state != "active" {
		events = append(events, callEvent{ID: id, Channel: channel, Stage: "returned", Outcome: state, At: when, Duration: ms})
	}
	return events
}
func TestMonitorStatisticsAndPages(t *testing.T) {
	scope := map[string]channelInfo{"a": {Project: "p"}, "b": {}, "hidden": {}}
	h := testHistory(t, scope)
	start := time.Date(2026, 1, 1, 21, 0, 0, 0, time.UTC)
	var events []callEvent
	for i, state := range []string{"success", "error", "success", "active", "unknown"} {
		n := int64((i + 1) * 100)
		events = append(events, sampleCall("a", state, start, &n)...)
	}
	for i := 0; i < 51; i++ {
		events = append(events, sampleCall("b", "success", start.Add(time.Hour), nil)...)
	}
	for _, state := range []string{"cancelled", "denied"} {
		events = append(events, sampleCall("a", state, start.Add(time.Hour), nil)...)
	}
	secret := sampleCall("hidden", "error", start, nil)
	if err := h.write(append(events, secret...)); err != nil {
		t.Fatal(err)
	}
	delete(scope, "hidden")
	if _, code := h.read(t.Context(), "/ui/call", url.Values{"id": {secret[0].ID}}); code != 404 {
		t.Fatal(code)
	}
	params := url.Values{"from": {"2026-01-02T00:00:00+03:00"}, "to": {"2026-01-01T22:00:00Z"}}
	totals5 := readMonitor(t, h, "stats", params)["totals"].(totals)
	raw, _ := json.Marshal(totals5)
	if totals5.Count != 5 || totals5.Active != 1 || totals5.Unknown != 1 || !strings.Contains(string(raw), `"Average":200,"Rate":0.33333`) {
		t.Fatal(string(raw))
	}
	stats := readMonitor(t, h, "stats", nil)
	all := stats["totals"].(totals)
	if all.Count != 58 || all.Measured != 3 || all.Denied != 1 || all.Cancelled != 1 || all.Success != 53 {
		t.Fatal(all)
	}
	for key, groups := range stats["groups"].(map[string]map[string]*totals) {
		sum := 0
		for value, g := range groups {
			sum += g.Count
			q := url.Values{key: {value}, "version": {stats["version"].(string)}}
			if key == "day" {
				q.Set("from", value+"T00:00:00Z")
				q.Set("to", "2026-01-02T00:00:00Z")
			}
			ids := map[string]bool{}
			last := ""
			for p := 0; p*25 < g.Count; p++ {
				q.Set("page", fmt.Sprint(p))
				for _, r := range readMonitor(t, h, "log", q)["calls"].([]callRecord) {
					if r.Channel == "hidden" || ids[r.ID] || key == "channel" && value == "b" && last != "" && last < r.ID {
						t.Fatal(r)
					}
					ids[r.ID] = true
					last = r.ID
				}
			}
			if len(ids) != g.Count {
				t.Fatal(key, value, len(ids), g.Count)
			}
		}
		if sum != all.Count {
			t.Fatal(key, sum)
		}
	}
	params.Set("tool", "execute_query")
	params.Set("project", "p")
	params.Set("channel", "a")
	params.Set("outcome", "error")
	if readMonitor(t, h, "log", params)["count"] != 1 {
		t.Fatal(params)
	}
	params.Set("project", "~")
	empty, _ := json.Marshal(readMonitor(t, h, "stats", params)["totals"])
	if !strings.Contains(string(empty), `"Average":null,"Rate":null`) {
		t.Fatal(string(empty))
	}
	if err := h.write(sampleCall("a", "success", time.Now(), nil)); err != nil {
		t.Fatal(err)
	}
	if _, code := h.read(t.Context(), "/ui/log", url.Values{"version": {stats["version"].(string)}}); code != 409 {
		t.Fatal(code)
	}
}
