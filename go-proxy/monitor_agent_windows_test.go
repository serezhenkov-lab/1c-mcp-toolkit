package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"toolkit-proxy/internal/rdpreport"
)

const sampleJob = "01978ba8-7b35-767f-aea1-17d679e66b75"
const sampleEnsure = "01978ba8-7b35-767f-aea1-17d679e66b76"

func terminalFixture(t *testing.T, channel, terminal bool) *proxyMonitor {
	t.Helper()
	scope := map[string]channelInfo{}
	if channel {
		scope["db-test"] = channelInfo{Connection: "file"}
	}
	m := &proxyMonitor{host: "127.0.0.1:8080", channels: scope, explicitScope: true, history: testHistory(t, scope), lookup: func(string) *lane { return nil }}
	if channel {
		if err := m.history.write(sampleCall("db-test", "success", time.Now().UTC(), nil)); err != nil {
			t.Fatal(err)
		}
	}
	source := func() object {
		now := time.Now().UnixMilli()
		return object{"terminal": "lab", "protocol": 1, "token": "private",
			"sessions": []object{{"state": "online", "access_mode": "standard", "last_seen_ms": now, "tools": []string{"rdp_upload", "private"}, "session": "private"}},
			"jobs": []object{{"request_id": sampleJob, "method": "upload", "state": "running", "updated_ms": now, "size": int64(100),
				"offset": int64(42), "source": "C:\\private", "secret": "private"},
				{"request_id": "01978ba8-7b35-767f-aea1-17d679e66b77", "method": "download", "state": "succeeded", "updated_ms": now, "size": int64(0), "offset": int64(0)},
				{"request_id": "01978ba8-7b35-767f-aea1-17d679e66b78", "method": "download", "state": "succeeded", "updated_ms": now},
				{"request_id": "01978ba8-7b35-767f-aea1-17d679e66b80", "method": "run_task", "state": "succeeded", "updated_ms": now, "parameters": "private", "scenario": rdpreport.Result{Version: "2.1", Steps: 3, Runs: 1, Rows: 2, SHA: strings.Repeat("a", 64)}},
				{"request_id": sampleEnsure, "method": "ensure_toolkit", "state": "succeeded", "updated_ms": now, "channel": "db-test", "toolkit": "ready"}}}
	}
	if terminal {
		m.agents.names = []string{"lab"}
		m.agents.sources = map[string]func() object{"lab": source}
		m.agents.history = map[string][]terminalCall{}
	}
	m.observeAgent("hidden-terminal", "rdp_upload", sampleJob, "running", time.Millisecond)
	m.observeAgent("lab", "chunk", sampleJob, "running", 0)
	m.observeAgent("lab", "rdp_upload", sampleJob, "running", time.Millisecond)
	m.observeAgent("lab", "rdp_upload", sampleJob, "running", time.Millisecond)
	m.observeAgent("lab", "rdp_task_status", sampleJob, "running", time.Millisecond)
	m.observeAgent("lab", "rdp_read_file", "private", "rejected", time.Millisecond)
	return m
}

func terminalAPI(t *testing.T, m *proxyMonitor, path string, expected int) string {
	t.Helper()
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://"+m.host+"/ui/"+path, nil))
	if w.Code != expected {
		t.Fatalf("%s status %d, want %d", path, w.Code, expected)
	}
	b := w.Body.String()
	if strings.Contains(b, "private") || strings.Contains(b, "hidden-terminal") || strings.Contains(b, "secret") {
		t.Fatalf("forbidden material at %s", path)
	}
	return b
}

func TestMonitorTerminalVisibility(t *testing.T) {
	for _, ch := range []bool{false, true} {
		for _, term := range []bool{false, true} {
			t.Run(fmt.Sprintf("channel=%t_terminal=%t", ch, term), func(t *testing.T) {
				m := terminalFixture(t, ch, term)
				list := terminalAPI(t, m, "channels", 200)
				if strings.Contains(list, "lab\"") != term || strings.Contains(list, "db-test") != ch {
					t.Fatal("scope mismatch", list)
				}
				code := 404
				if term {
					code = 200
				}
				card := terminalAPI(t, m, "channels?terminal=lab", code)
				history := terminalAPI(t, m, "terminals?terminal=lab&request_id="+sampleEnsure, code)
				for _, b := range []string{card, history} {
					if strings.Contains(b, "db-test") != (ch && term) || strings.Contains(b, sampleEnsure) != term || strings.Contains(b, `"toolkit":"ready"`) != (ch && term) {
						t.Fatal("bad channel link", b)
					}
				}
				stats := terminalAPI(t, m, "stats", 200)
				var out struct {
					Totals          totals
					TerminalHistory bool `json:"terminal_history"`
				}
				if json.Unmarshal([]byte(stats), &out) != nil || out.TerminalHistory != term || (out.Totals.Count == 1) != ch || strings.Contains(stats, "rdp_upload") {
					t.Fatal("database stats", stats)
				}
				if term {
					h := terminalAPI(t, m, "terminals", 200)
					for _, expected := range []string{`"count":4`, `"polls":1`, `"tasks":1`, `"failures":1`, `"rdp_upload":2`} {
						if !strings.Contains(h, expected) {
							t.Fatalf("%s missing from %s", expected, h)
						}
					}
					if !strings.Contains(terminalAPI(t, m, "terminals?q=UPloAd", 200), `"count":2`) {
						t.Fatal("search")
					}
					if !strings.Contains(terminalAPI(t, m, "terminals?tool=rdp_read_file&state=rejected", 200), `"count":1`) {
						t.Fatal("filter")
					}
					if !strings.Contains(terminalAPI(t, m, "terminals?q=hidden-terminal", 200), `"count":0`) {
						t.Fatal("hidden count")
					}
					if !strings.Contains(terminalAPI(t, m, "terminals?tool=rdp_task_status", 200), `"tasks":0`) {
						t.Fatal("poll as launch")
					}
				}
				terminalAPI(t, m, "channels?terminal=hidden-terminal", 404)
				terminalAPI(t, m, "terminals?terminal=hidden-terminal", 404)
				terminalAPI(t, m, "terminals?request_id="+sampleJob, 404)
				terminalAPI(t, m, "terminals?terminal=lab&terminal=hidden-terminal", 400)
				terminalAPI(t, m, "terminals?page=-1", 400)
				terminalAPI(t, m, "terminals?channel=db-test", 400)
				if ch && strings.Contains(terminalAPI(t, m, "channels?channel=db-test", 200), sampleJob) {
					t.Fatal("reverse link")
				}
			})
		}
	}
}

func TestMonitorTerminalFileSize(t *testing.T) {
	m := &proxyMonitor{host: "127.0.0.1:8080"}
	m.agents.names = []string{"lab"}
	for _, tc := range []struct {
		method       string
		size, offset any
		known        bool
	}{
		{"download", nil, nil, false},
		{"upload", int64(0), int64(0), true},
		{"download", int64(42), int64(42), true},
		{"upload", int64(42), nil, false},
		{"download", nil, int64(0), false},
		{"upload", "0", int64(0), false},
		{"download", int64(0), int64(1), false},
	} {
		raw := object{"request_id": sampleJob, "method": tc.method, "state": "succeeded", "sha256": "private", "target": "private.xml"}
		if tc.size != nil {
			raw["size"] = tc.size
		}
		if tc.offset != nil {
			raw["offset"] = tc.offset
		}
		m.agents.sources = map[string]func() object{"lab": func() object {
			return object{"terminal": "lab", "jobs": []object{raw}}
		}}
		body := terminalAPI(t, m, "terminals?terminal=lab&request_id="+sampleJob, 200)
		var out struct{ Job object }
		if err := json.Unmarshal([]byte(body), &out); err != nil || out.Job["state"] != "succeeded" {
			t.Fatalf("invalid job: %v", err)
		}
		size, hasSize := out.Job["size"]
		offset, hasOffset := out.Job["offset"]
		if hasSize != tc.known || hasOffset != tc.known || tc.known && (size != float64(tc.size.(int64)) || offset != float64(tc.offset.(int64))) {
			t.Fatalf("file progress for %+v: size=%v offset=%v", tc, size, offset)
		}
	}
}

func TestMonitorTerminalAccessAndBounds(t *testing.T) {
	m := terminalFixture(t, false, true)
	for _, bad := range [][]string{{""}, {"bad/path"}, {"lab", "LAB"}, make([]string, 33)} {
		cfg := defaultSettings()
		cfg.Monitor.Terminals = bad
		if _, err := monitorChannels(cfg); err == nil {
			t.Fatal("invalid allowlist")
		}
	}
	for i := 0; i <= terminalCallLimit; i++ {
		m.observeAgent("lab", "rdp_status", "private", "private", time.Millisecond)
	}
	if len(m.agents.history["lab"]) != terminalCallLimit {
		t.Fatal("unbounded history")
	}
	b := terminalAPI(t, m, "terminals", 200)
	if strings.Count(b, `"tool":"rdp_status"`) != terminalPageSize || strings.Contains(b, sampleJob) {
		t.Fatal("history limit")
	}
	terminalAPI(t, m, "terminals?terminal=lab&request_id="+uuid.Must(uuid.NewV7()).String(), 404)
	for _, method := range []string{"POST", "DELETE", "PUT"} {
		w := httptest.NewRecorder()
		m.ServeHTTP(w, httptest.NewRequest(method, "http://"+m.host+"/ui/terminals", nil))
		if w.Code != 405 {
			t.Fatal("writable agent endpoint")
		}
	}
	m.usePassword = true
	m.password = &monitorPassword{}
	terminalAPI(t, m, "terminals", 401)
}

// Opt in explicitly. Serve the embedded UI against real monitor responses from
// four synthetic scopes. No external services or terminal sessions are needed.
func TestMonitorTerminalBrowser(t *testing.T) {
	if os.Getenv("TOOLKIT_AGENT_BROWSER") != "1" {
		t.Skip("set TOOLKIT_AGENT_BROWSER=1 to run Playwright")
	}
	args := []string{"verify_monitor_agent.cjs"}
	for _, ch := range []bool{false, true} {
		for _, term := range []bool{false, true} {
			m := terminalFixture(t, ch, term)
			srv := httptest.NewUnstartedServer(m)
			m.host = srv.Listener.Addr().String()
			srv.Start()
			t.Cleanup(srv.Close)
			args = append(args, srv.URL)
		}
	}
	cmd := exec.CommandContext(t.Context(), "node", args...)
	views, err := json.Marshal(append(append(append(terminalLifecycle(t), reportReplayViews(t)...), screenshotViews(t)...), formViews(t)...))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin = strings.NewReader(string(views))
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("browser: %v\n%s", err, b)
	}
	t.Log(string(b))
}
