package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testDVCMonitor(t *testing.T, password bool, allow map[string]channelInfo) *proxyMonitor {
	t.Helper()
	cfg := defaultSettings()
	cfg.Channels, cfg.httpChannel = []string{"files"}, "http"
	cfg.Monitor.Channels = allow
	scope, err := monitorChannels(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m := &proxyMonitor{host: "127.0.0.1", usePassword: password, channels: scope, configured: allow,
		explicitScope: allow != nil, history: testHistory(t, scope), lookup: func(string) *lane { return nil }}
	if password {
		m.password = parseMonitorPassword(hashMonitorPassword([]byte("fixture")))
	}
	return m
}

func TestDVCMonitorScope(t *testing.T) {
	h := testDVCHub(t)
	m := testHello()
	// Loaded bindings use the same policy as live registrations.
	r, err := h.install(m, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		password bool
		allow    map[string]channelInfo
		visible  bool
	}{
		{false, nil, true}, {false, map[string]channelInfo{m.Channel: {Connection: "rdp_dvc"}}, true},
		{false, map[string]channelInfo{}, false}, {false, map[string]channelInfo{m.Channel: {Connection: "http"}}, false},
		{true, nil, true}, {true, map[string]channelInfo{}, false},
		{true, map[string]channelInfo{m.Channel: {Connection: "http"}}, false},
		{true, map[string]channelInfo{m.Channel: {Connection: "rdp_dvc"}}, true},
	} {
		monitor := testDVCMonitor(t, tc.password, tc.allow)
		h.connectMonitor(monitor)
		if got := monitor.visible()[m.Channel].dvc == r; got != tc.visible {
			t.Fatalf("visibility %v for %+v", got, tc)
		}
		for _, path := range []string{"channels", "settings", "stats", "log", "call?id=missing"} {
			req := httptest.NewRequest("GET", "http://"+monitor.host+"/ui/"+path, nil)
			req.Header.Set("Authorization", "Bearer "+r.token)
			rec := httptest.NewRecorder()
			monitor.ServeHTTP(rec, req)
			if tc.password && rec.Code != 401 || (!tc.visible || tc.password) && strings.Contains(rec.Body.String(), "rdp_dvc") {
				t.Fatal(path, rec.Code)
			}
			if !tc.password && tc.visible && path == "channels" && (rec.Code != 200 || !strings.Contains(rec.Body.String(), "rdp_dvc")) {
				t.Fatal(path, rec.Code)
			}
		}
	}
}

func TestDVCMonitorHistoryIsolation(t *testing.T) {
	m := testDVCMonitor(t, true, nil)
	h := testDVCHub(t)
	h.connectMonitor(m)
	first := testHello()
	if _, err := h.install(first, ""); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	if err := m.history.write([]callEvent{{ID: id, Channel: first.Channel, Tool: "get_metadata", Stage: "started", At: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	if m.history.last(first.Channel) == nil {
		t.Fatal("missing first call")
	}
	profile := h.proxy
	for _, change := range []string{"owner", "binding", "profile", "database", "legacy"} {
		h.proxy = profile
		next := first
		switch change {
		case "owner":
			next.Principal = uuid.NewString()
		case "binding":
			next.Binding = uuid.NewString()
		case "profile":
			h.proxy = uuid.NewString()
		case "database":
			next.DB = strings.Repeat("b", 64)
		case "legacy":
			scope := map[string]channelInfo{first.Channel: {Connection: "http"}}
			m.history.extra.Store(&scope)
		}
		if change != "legacy" {
			if _, err := h.install(next, ""); err != nil {
				t.Fatal(err)
			}
		}
		if _, code := m.history.read(t.Context(), "/ui/call", url.Values{"id": {id}}); code != 404 || m.history.last(first.Channel) != nil {
			t.Fatal("foreign call", change)
		}
		if readMonitor(t, m.history, "log", nil)["count"] != 0 || readMonitor(t, m.history, "stats", nil)["totals"].(totals).Count != 0 {
			t.Fatal("foreign aggregate", change)
		}
	}
}

// Optional headless browser follows the very same transport transitions as
// the Go assertions. No control routes, mock JSON endpoints or installed proxy.
func monitorBrowser(t *testing.T, m *proxyMonitor, h *dvcHub) func(string) {
	if os.Getenv("DVC_MONITOR_BROWSER") != "1" {
		return func(string) {}
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !h.route(req.URL.Query().Get("channel"), w, req) {
			m.ServeHTTP(w, req)
		}
	}))
	m.host = srv.Listener.Addr().String()
	srv.Start()
	t.Cleanup(srv.Close)
	// testing cancels t.Context before cleanup. Let the browser close on EOF.
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "node", "verify_monitor_dvc.cjs", srv.URL)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	scan := bufio.NewScanner(out)
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	return func(step string) {
		if _, err := fmt.Fprintln(in, step); err != nil || !scan.Scan() || scan.Text() != step {
			t.Fatalf("browser step %s: %v %v %s", step, err, scan.Err(), scan.Text())
		}
		t.Log("browser", step)
	}
}

func TestDVCMonitorLifecycle(t *testing.T) {
	m := testDVCMonitor(t, true, map[string]channelInfo{"test-a": {Connection: "rdp_dvc"}, "http": {}, "files": {Connection: "rdp"}})
	h := testDVCHub(t)
	h.connectMonitor(m)
	hidden := testHello()
	hidden.Channel = "private-route"
	if _, err := h.install(hidden, ""); err != nil {
		t.Fatal(err)
	}
	other := clientDVC(t, h, hidden.Channel)
	if _, err := other.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_channel_status", Arguments: object{}}); err != nil {
		t.Fatal(err)
	}
	hello := testHello()
	hello.Tools = append(hello.Tools, "execute_code")
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, hello, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[hello.Channel]
	browser := monitorBrowser(t, m, h)
	for _, path := range []string{"channels", "log", "stats", "call", "settings"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "http://"+m.host+"/ui/"+path+"?channel="+hello.Channel, nil)
		if h.route(hello.Channel, rec, req) {
			t.Fatal("DVC intercepted monitor filter", path)
		}
		m.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatal("filtered monitor did not require login", path, rec.Code)
		}
	}
	check := func(link, stage string, ready bool) {
		t.Helper()
		view := r.monitorView()
		if view["link"] != link || view["stage"] != stage || view["can_dispatch"] != ready || view["lastSeen"] == nil {
			t.Fatal(view)
		}
		// Compare the MCP handler directly here: recording another SDK call
		// would replace the in-flight operation in the browser's "last" column.
		status := r.invoke(t.Context(), "get_channel_status", object{})
		for _, key := range []string{"transport", "link", "reason", "dispatch_reason", "can_dispatch", "session_count"} {
			if status[key] != view[key] {
				t.Fatalf("%s: %s differs between MCP and the monitor", stage, key)
			}
		}
		for _, key := range []string{"transport_contact", "form_contact"} {
			if status[key].(object)["state"] != view[key].(object)["state"] {
				t.Fatalf("%s: different %s freshness", stage, key)
			}
		}
		browser(stage)
	}
	check("online", "idle", true)
	sdk := clientDVC(t, h, hello.Channel)
	reply, err := sdk.CallTool(t.Context(), &mcp.CallToolParams{Name: "execute_code_operation", Arguments: object{
		"code": "private-code", "request_id": "private-request", "wait_timeout_ms": 0}})
	if err != nil || reply.IsError {
		t.Fatal(err, reply)
	}
	req := receiveDVC(t, w, dRequest)
	event := keyDVC(req)
	event["generation"], event["state"] = gen, "awaiting_approval"
	sendDVC(t, w, dState, event)
	sendDVC(t, w, dPing, object{"generation": gen, "nonce": hello.Attempt})
	receiveDVC(t, w, dPong)
	var id string
	wait := func(state string) {
		t.Helper()
		for until := time.Now().Add(4 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
			if last := m.history.last(hello.Channel); last != nil {
				id = last.(object)["ID"].(string)
				card := readMonitor(t, m.history, "call", url.Values{"id": {id}})
				rec := card["call"].(callRecord)
				if rec.OperationState != state {
					continue
				}
				if rec.Job != req["operation_id"] || rec.Operation != rec.Job || rec.MCP != "success" || rec.Transport != "Streamable HTTP" || rec.Info.Connection != "rdp_dvc" {
					t.Fatal(rec)
				}
				if state == "succeeded" && (rec.Receipt != "success" || rec.Times["received"].IsZero()) {
					t.Fatal(rec)
				}
				raw, _ := json.Marshal(card)
				for _, s := range []string{"private-", hello.Binding, hello.DB, hello.Principal, gen, r.token, "dvc:"} {
					if strings.Contains(string(raw), s) {
						t.Fatal("private field in card")
					}
				}
				return
			}
		}
		t.Fatalf("missing state %s", state)
	}
	wait("awaiting_approval")
	check("online", "awaiting_approval", false)
	event["state"] = "running"
	sendDVC(t, w, dState, event)
	wait("running")
	check("online", "running", false)
	r.mu.Lock()
	stopped := r.active.stopped
	r.mu.Unlock()
	w.pipe.Close()
	<-stopped
	wait("unknown")
	check("offline", "offline", false)
	*hello.Resume = true
	hello.Attempt = uuid.NewString()
	w = localDVC(t, h)
	gen = boundDVC(t, h, w, hello, keyDVC(req))
	receiveDVC(t, w, dResume)
	check("syncing", "syncing", false)
	resultDVC(t, w, gen, req, "private-response")
	readyDVC(t, h, w, gen)
	wait("succeeded")
	check("online", "idle", true)
	stats := readMonitor(t, m.history, "stats", nil)["groups"].(map[string]map[string]*totals)["channel"]
	if len(stats) != 1 || stats[hello.Channel] == nil || stats[hello.Channel].Count != 1 || readMonitor(t, m.history, "log", url.Values{"channel": {hello.Channel}})["count"] != 1 {
		t.Fatal(stats)
	}
}

func TestDVCMonitorOfflineLookup(t *testing.T) {
	m, r, id, _ := offlineMonitorOperation(t)
	sdk := clientDVC(t, r.h, r.name)
	reply, err := sdk.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_operation", Arguments: object{"operation_id": id}})
	if err != nil || reply.IsError {
		t.Fatal(err, reply)
	}
	status := reply.StructuredContent.(object)["result"].(object)
	if status["success"] != true || status["status"] != "unknown" || status["result_available"] != false ||
		status["result_unavailable_reason"] != "reconciling" {
		t.Fatal("unexpected offline status", status)
	}
	for until := time.Now().Add(4 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		calls := readMonitor(t, m.history, "log", nil)["calls"].([]callRecord)
		if len(calls) != 2 || calls[0].MCP == "" || calls[1].MCP == "" {
			continue
		}
		for _, c := range calls {
			if c.Operation != id || c.MCP != "success" || c.ExecutionOutcome != status["execution_outcome"] ||
				c.DeliveryStatus != status["delivery_status"] || c.ResultReason != status["result_unavailable_reason"] ||
				c.ResultAvailable == nil || *c.ResultAvailable {
				t.Fatalf("%s: monitor receipt differs from MCP: %+v", c.Tool, c.operationView)
			}
		}
		dispatchCount(t, r.h.j, "SELECT count(*) FROM dvc_delivery", 1)
		return
	}
	t.Fatal("missing operation or offline lookup")
}

func TestDVCMonitorReceiptReplayDisconnect(t *testing.T) {
	h := testDVCHub(t)
	m := testDVCMonitor(t, true, nil)
	h.connectMonitor(m)
	hello := testHello()
	hello.Tools = append(hello.Tools, "execute_code")
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, hello, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[hello.Channel]
	closeStream := func() {
		r.mu.Lock()
		stopped := r.active.stopped
		r.mu.Unlock()
		w.pipe.Close()
		<-stopped
	}
	sdk := clientDVC(t, h, hello.Channel)
	reply, err := sdk.CallTool(t.Context(), &mcp.CallToolParams{Name: "execute_code_operation", Arguments: object{
		"request_id": "replay", "code": "test", "wait_timeout_ms": 0}})
	if err != nil || reply.IsError {
		t.Fatal(err, reply)
	}
	req := receiveDVC(t, w, dRequest)
	event := keyDVC(req)
	event["generation"], event["state"] = gen, "running"
	sendDVC(t, w, dState, event)
	resultDVC(t, w, gen, req, "saved")
	receiveDVC(t, w, dSynced)
	closeStream() // Ready never arrived.
	*hello.Resume, hello.Attempt = true, uuid.NewString()
	w = localDVC(t, h)
	boundDVC(t, h, w, hello, keyDVC(req))
	receiveDVC(t, w, dResume)
	closeStream() // The terminal lost the link again while replaying the receipt.
	status := r.snapshot(req["operation_id"].(string))
	if status["status"] != "succeeded" || status["result_available"] != true || status["ack_pending"] != true {
		t.Fatal("lost stored body", status)
	}
	for until := time.Now().Add(4 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		last := m.history.last(hello.Channel)
		if last == nil {
			continue
		}
		c := readMonitor(t, m.history, "call", url.Values{"id": {last.(object)["ID"].(string)}})["call"].(callRecord)
		if c.Times["delivery_unknown"].IsZero() {
			continue
		}
		if c.Operation != req["operation_id"] || c.OperationState != status["status"] ||
			c.ExecutionOutcome != status["execution_outcome"] || c.DeliveryStatus != status["delivery_status"] || c.ResultReason != "" {
			t.Fatalf("disconnect replaced committed outcome: %+v", c.operationView)
		}
		dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 1)
		return
	}
	t.Fatal("missing replay interruption")
}
