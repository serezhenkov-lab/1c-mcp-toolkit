package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Session headers on the continuation POST must not affect ownership.
type debugSSEHeaders struct{ getKey, postKey string }

func (h debugSSEHeaders) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if req.Method == http.MethodPost {
		req.Header.Set("Mcp-Session-Id", "same-client-claim")
		req.Header.Set(profileKeyHeader, h.postKey)
	} else if h.getKey != "" {
		req.Header.Set(profileKeyHeader, h.getKey)
	}
	return http.DefaultTransport.RoundTrip(req)
}

func debugSSEServer(t *testing.T, d *fileDebugger) (func(string, string, string) *mcp.ClientSession, func()) {
	t.Helper()
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	d.lane.fileChannel = true
	server := toolServerWithDebugger(d.lane, d.lane.files, defs, nil, d)
	host := httptest.NewServer(channelMCPHandler(func(*http.Request) *mcp.Server { return server }))
	t.Cleanup(host.Close)
	return func(channel, getKey, postKey string) *mcp.ClientSession {
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		session, err := client.Connect(t.Context(), &mcp.SSEClientTransport{
			Endpoint:   host.URL + "/mcp?channel=" + channel,
			HTTPClient: &http.Client{Transport: debugSSEHeaders{getKey, postKey}},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { session.Close() })
		return session
	}, host.CloseClientConnections
}

func debugSSECall(t *testing.T, session *mcp.ClientSession, name string, args object, allow bool) object {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || out.IsError == allow {
		t.Fatalf("%s: %v %v", name, out, err)
	}
	result, _ := out.StructuredContent.(object)
	return result
}

func TestSSEFileDebuggerCancellation(t *testing.T) {
	_, lane, j := localFixture(t)
	lane.slot <- struct{}{} // no dispatch until the previous command leaves
	d := &fileDebugger{lane: lane}
	connect, disconnect := debugSSEServer(t, d)
	s := connect(lane.name, "", "")
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.CallTool(t.Context(), &mcp.CallToolParams{Name: "debug_attach", Arguments: object{}})
	}()
	wait := func(count int) {
		t.Helper()
		for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
			lane.mutex.Lock()
			n := len(lane.diag.waiters)
			lane.mutex.Unlock()
			if n == count {
				return
			}
			select {
			case <-done:
				if count != 0 {
					t.Fatal("debug_attach never entered the queue")
				}
			default:
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("expected %d queued bindings", count)
	}
	wait(1)
	// SDK Close waits for outstanding RPCs first. Break the actual GET instead.
	disconnect()
	wait(0)
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)
}

// The file worker stands in for the EPF. Forward only the command and XML to
// the same fake dbgs used by the embedded-debug tests.
func relayFileDebug(t *testing.T, root string, client dbgsClient) *atomic.Int32 {
	t.Helper()
	var sent atomic.Int32
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { stop(); <-done })
	go func() {
		defer close(done)
		seen := map[string]bool{}
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			files, _ := filepath.Glob(filepath.Join(root, "debug-*", "*.dbgs-request"))
			for _, path := range files {
				if seen[path] {
					continue
				}
				req, err := readObject(path, 128<<10)
				if err != nil {
					continue
				}
				seen[path] = true
				sent.Add(1)
				reply, err := client.http.Post(client.endpoint+"?cmd="+req["cmd"].(string), "application/xml", strings.NewReader(req["body"].(string)))
				if err != nil {
					t.Error(err)
					return
				}
				body, err := io.ReadAll(reply.Body)
				reply.Body.Close()
				if err != nil {
					t.Error(err)
					return
				}
				if err = publish(strings.TrimSuffix(path, ".dbgs-request")+".dbgs-response", object{"status": reply.StatusCode, "body": string(body)}); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}()
	return &sent
}

func TestSSEFileDebuggerSlowBind(t *testing.T) {
	if testing.Short() {
		t.Skip("exercises the real file debugger deadline")
	}
	root, l, j := localFixture(t)
	_, fixture, _ := embeddedFixture(t)
	d := &fileDebugger{lane: l}
	t.Cleanup(d.close)
	connect, _ := debugSSEServer(t, d)
	client := connect(l.name, "", "")
	// Both phases fit individually. Their sum exceeds the former shared
	// deadline, while the first dbgs request still fits its 8s HTTP timeout.
	_, attached := bindFileDebugger(t, client, root, l, j, 16*time.Second)
	time.Sleep(5 * time.Second)
	relayFileDebug(t, l.directory, fixture.client)
	if !<-attached {
		t.Fatal("slow file bind consumed the debugger's timeout")
	}
	debugSSECall(t, client, "debug_detach", object{}, true)
}

func bindFileDebugger(t *testing.T, client *mcp.ClientSession, root string, l *lane, j *journal, delay time.Duration) (string, <-chan bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), delay+10*time.Second)
	t.Cleanup(cancel)
	attached := make(chan bool, 1)
	go func() {
		out, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "debug_attach", Arguments: object{}})
		attached <- err == nil && !out.IsError
	}()
	var id string
	for id == "" {
		select {
		case <-ctx.Done():
			t.Fatal("missing debug binding")
		case <-attached:
			t.Fatal("debug_attach skipped the file channel")
		case <-time.After(5 * time.Millisecond):
			l.mutex.Lock()
			if l.active != nil && l.active.tool == "_debug_file_bind" {
				id = l.active.id
			}
			l.mutex.Unlock()
		}
	}
	waitRequest(t, l, id)
	markClaim(t, l, id)
	time.Sleep(delay)
	if err := publish(filepath.Join(l.directory, id+".response.json"), object{"id": id, "success": true, "result": object{"session_number": 7}}); err != nil {
		t.Fatal(err)
	}
	if err := l.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	return id, attached
}

func TestSSEFileDebuggerOwners(t *testing.T) {
	root, l, j := localFixture(t)
	_, fixture, stops := embeddedFixture(t)
	sent := relayFileDebug(t, l.directory, fixture.client)
	d := &fileDebugger{lane: l}
	d.profiles = fixture.profiles
	t.Cleanup(d.close)
	connect, _ := debugSSEServer(t, d)
	key := uuid.NewString()
	first := connect(l.name, key, "")
	other := connect(l.name, uuid.NewString(), key)
	foreign := connect("other", key, key)
	debugSSECall(t, first, "debug_measure_list", object{}, true)
	debugSSECall(t, foreign, "debug_measure_list", object{}, false)
	// Complete a real file-channel binding using only the disposable lane.
	id, attached := bindFileDebugger(t, first, root, l, j, 0)
	if !<-attached {
		t.Fatal("attach failed")
	}
	if debugSSECall(t, first, "debug_status", object{}, true)["attached"] != true {
		t.Fatal("owner not attached")
	}
	before := sent.Load()
	if debugSSECall(t, other, "debug_status", object{}, true)["available"] != false {
		t.Fatal("foreign debugger visible")
	}
	for _, name := range []string{"debug_attach", "debug_detach", "debug_measure_start"} {
		debugSSECall(t, other, name, object{}, false)
	}
	if sent.Load() != before {
		t.Fatal("foreign debug dispatch")
	}
	start := debugSSECall(t, first, "debug_measure_start", object{"timeout_seconds": 30}, true)
	if start["recoverable"] != true {
		t.Fatal("missing recovery")
	}
	ref := object{"measurement_id": start["measurement_id"]}
	first.Close()
	before = sent.Load()
	debugSSECall(t, other, "debug_measure_recover", ref, false)
	debugSSECall(t, foreign, "debug_measure_recover", ref, false)
	debugSSECall(t, other, "debug_measure_stop", ref, false)
	if sent.Load() != before {
		t.Fatal("foreign profile dispatch")
	}
	next := connect(l.name, key, "")
	debugSSECall(t, next, "debug_measure_recover", ref, true)
	page := debugSSECall(t, next, "debug_measure_stop", ref, true)
	if page["total_rows"] != float64(1) || stops.Load() != 1 {
		t.Fatal("missing profile", page)
	}
	debugSSECall(t, next, "debug_measure_clear", ref, true)
	next.Close()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		d.mu.Lock()
		released := d.session == nil && d.owner == "" && d.dir == ""
		d.mu.Unlock()
		if released {
			if _, err := os.Stat(filepath.Join(l.directory, "debug-"+id, "active")); !os.IsNotExist(err) {
				t.Fatal("binding retained")
			}
			dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 1)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("SSE close retained the debugger")
}
