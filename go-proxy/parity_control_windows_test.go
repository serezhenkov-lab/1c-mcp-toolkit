package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Session and approval commands go only to the simulated form in a temporary
// registry. The SDK, MCP server, poll handlers and file worker are real.
func TestParityFormControls(t *testing.T) {
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"http", "file"} {
		for _, protocol := range []string{"streamable", "sse"} {
			t.Run(route+"/"+protocol, func(t *testing.T) {
				testParityFormControls(t, defs, route == "file", protocol == "sse")
			})
		}
	}
}

func testParityFormControls(t *testing.T, defs map[string]*definition, file, sse bool) {
	reg := testRegistry(t, t.TempDir(), nil)
	form := testHello()
	if _, why := reg.bind(form.Channel, form.DB, form.Instance, form.Attempt, file, time.Now()); why != "" {
		t.Fatal(why)
	}
	l := reg.lanes[form.Channel]
	waitParityHandoff(t, "control form registration", l.available.Load)
	server := toolServer(l, reg.j, defs, &channelDirectory{router: reg.router, lanes: reg.lanes})
	backend := httptest.NewServer(channelMCPHandler(func(*http.Request) *mcp.Server { return server }))
	defer backend.Close()
	endpoint := backend.URL + "/mcp?channel=" + form.Channel
	var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint}
	if sse {
		tr = &mcp.SSEClientTransport{Endpoint: endpoint}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "controls", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	via := routeHTTP
	if file {
		via = routeFile
	}
	tools := catalogRoute(t, list.Tools, defs, via, false)
	handler := receiptHandlers(reg)
	commands := []struct {
		name       string
		args, data object
	}{
		{"set_approval_mode", object{"mode": "deny"}, object{"mode": "deny", "previous_mode": "ask", "scope": "session"}},
		{"restart_1c_session", object{}, object{"restart_requested": true}},
		{"close_1c_session", object{}, object{"close_requested": true}},
	}
	seen := map[string]bool{}
	for _, c := range commands {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			var reply *mcp.CallToolResult
			var callErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				reply, callErr = session.CallTool(ctx, &mcp.CallToolParams{Name: c.name, Arguments: c.args})
			}()
			var id string
			waitParityHandoff(t, "pending control command", func() bool {
				select {
				case <-done:
					t.Fatal("call returned before delivery", reply, callErr)
				default:
				}
				l.mutex.Lock()
				defer l.mutex.Unlock()
				if l.active == nil || file && !l.active.dispatched {
					return false
				}
				id = l.active.id
				return true
			})
			if !canonical(id) || seen[id] {
				t.Fatal("invalid or reused command ID", id)
			}
			seen[id] = true
			verify := func(job object) {
				t.Helper()
				if job["id"] != id || job["tool"] != c.name || !reflect.DeepEqual(job["params"], c.args) || job["lifecycle_version"] != nil {
					t.Fatal("wrong control delivery", job)
				}
			}
			body := object{"id": id, "success": true, "data": c.data}
			if file {
				parityControlFile(t, l, id, body, verify)
			} else {
				parityControlHTTP(t, handler, form, body, verify)
			}
			<-done
			if callErr != nil || reply.IsError {
				t.Fatal(reply, callErr)
			}
			checkCatalogResponse(t, tools[c.name], reply)
			if got := reply.StructuredContent.(object)["result"]; !reflect.DeepEqual(got, object{"success": true, "data": c.data}) {
				t.Fatal("changed control response", got)
			}
			l.mutex.Lock()
			idle := l.active == nil && l.control == nil && l.queuedLocked() == 0 && len(l.slot) == 0
			l.mutex.Unlock()
			if !idle {
				t.Fatal("unfinished or duplicate control")
			}
		})
	}
	for _, table := range []string{"operations", "http_delivery", "http_result_ack"} {
		dispatchCount(t, reg.j, "SELECT count(*) FROM "+table, 0)
	}
	if file {
		dispatchCount(t, reg.j, "SELECT count(*) FROM file_dispatch", len(seen))
		dispatchCount(t, reg.j, "SELECT count(DISTINCT tool) FROM file_dispatch WHERE state='finished' AND cleaned=1 AND ack_reaped=1 AND operation_id IS NULL", len(seen))
	}
}

func parityControlHTTP(t *testing.T, handler http.Handler, form dvcHello, body object, verify func(object)) {
	t.Helper()
	poll := func(want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", "/1c/poll?channel="+form.Channel+"&timeout=0", nil)
		req.Header.Set("X-Toolkit-Instance", form.Instance)
		req.Header.Set("X-Toolkit-Attempt", form.Attempt)
		req.Header.Set("X-Toolkit-Database", form.DB)
		req.Header.Set("X-Toolkit-Result-Lease", "1")
		req.Header.Set("X-Toolkit-Result-Receipt", "1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("poll returned %d, want %d", rec.Code, want)
		}
		return rec
	}
	rec := poll(http.StatusOK)
	lease := rec.Header().Get("X-Toolkit-Lease")
	var job object
	if !canonical(lease) || json.Unmarshal(rec.Body.Bytes(), &job) != nil || job["result_receipt_version"] != nil {
		t.Fatal("invalid HTTP control delivery")
	}
	verify(job)
	poll(http.StatusNoContent)
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	receiptPost(t, handler, form.Channel, lease, string(raw), http.StatusOK)
	// Unlike durable operations, synchronous controls have no replayable receipt.
	receiptPost(t, handler, form.Channel, lease, string(raw), http.StatusConflict)
	poll(http.StatusNoContent)
}

func parityControlFile(t *testing.T, l *lane, id string, body object, verify func(object)) {
	t.Helper()
	job, err := readObject(waitRequest(t, l, id), 4096)
	if err != nil || job["channel"] != l.name {
		t.Fatal("invalid file control delivery", err)
	}
	verify(job)
	markClaim(t, l, id)
	prefix := filepath.Join(l.directory, id)
	body["file_ack_version"] = 1
	// The receipt covers the exact bytes on disk, including the trailing LF.
	temp, raw, err := stageJSON(l.directory, body)
	if err != nil {
		t.Fatal(err)
	}
	if err := moveRequest(t.Context(), temp, prefix+".response.json"); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(raw)
	waitParityHandoff(t, "file control acknowledgement", func() bool {
		var ack object
		err := retrySharing(func() error {
			var readErr error
			ack, readErr = readObject(prefix+".ack.json", 4096)
			return readErr
		})
		if os.IsNotExist(err) {
			return false
		}
		if err != nil || ack["version"] != json.Number("1") || ack["id"] != id || ack["channel"] != l.name ||
			ack["session"] != filepath.Base(l.directory) || ack["sha256"] != base64.StdEncoding.EncodeToString(hash[:]) {
			t.Fatal("invalid file control receipt", ack, err)
		}
		return true
	})
	if err := moveRequest(t.Context(), prefix+".ack.json", prefix+".ack.received"); err != nil {
		t.Fatal(err)
	}
	waitParityHandoff(t, "file control cleanup", func() bool {
		var n int
		return l.files.db.QueryRow("SELECT count(*) FROM file_dispatch WHERE id=? AND cleaned=1 AND ack_reaped=1", id).Scan(&n) == nil && n == 1
	})
	if paths, err := filepath.Glob(filepath.Join(l.directory, "*.request.json")); err != nil || len(paths) != 0 {
		t.Fatal("duplicate file delivery", paths, err)
	}
}
