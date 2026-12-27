package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestChannelOperationReplay(t *testing.T) {
	reg, h := openUnifiedStand(t, t.TempDir())
	m := testHello()
	m.Tools = append(m.Tools, "execute_code")
	const code = "Результат = 1 < 2;"
	params := func(key string) object {
		return object{"code": code, "request_id": key, "wait_timeout_ms": json.Number("0")}
	}
	if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, false, time.Now()); why != "" {
		t.Fatal(why)
	}
	l := reg.lanes[m.Channel]
	a := lookupArgs{RequestID: "local", Code: code, ExecutionContext: "server"}
	id, created, err := reg.j.reserve(l, a, "", nil)
	if err != nil || !created {
		t.Fatal(err)
	}
	if err := reg.j.running(id); err != nil {
		t.Fatal(err)
	}
	if err := reg.j.finish(id, object{"success": true}); err != nil {
		t.Fatal(err)
	}
	if reg.leave(m.Channel, m.Instance, m.Attempt, reg.receipt(m.Channel, m.Instance, m.Attempt), false) != "released" {
		t.Fatal("release")
	}
	m.Attempt = uuid.NewString()
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[m.Channel]
	for _, got := range []object{r.invoke(t.Context(), "execute_code_operation", params("local")), r.invoke(t.Context(), "get_operation", object{"operation_id": id}), r.invoke(t.Context(), "get_operation_by_request_id", object{"request_id": "local"})} {
		if got["operation_id"] != id {
			t.Fatal(got)
		}
	}
	different := params("local")
	different["code"] = "Результат = 42;"
	if got := r.invoke(t.Context(), "execute_code_operation", different); got["error"] != "request_conflict" {
		t.Fatal(got)
	}
	remote := r.invoke(t.Context(), "execute_code_operation", params("remote"))
	req := receiveDVC(t, w, dRequest)
	if req["operation_id"] != remote["operation_id"] {
		t.Fatal(remote)
	}
	event := keyDVC(req)
	event["generation"], event["state"] = gen, "running"
	sendDVC(t, w, dState, event)
	resultDVC(t, w, gen, req, "ok")
	readyDVC(t, h, w, gen)
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
	if _, why := reg.bind(m.Channel, m.DB, m.Instance, uuid.NewString(), true, time.Now()); why != "" {
		t.Fatal(why)
	}
	l = reg.lanes[m.Channel]
	a.RequestID = "remote"
	backend := httptest.NewServer(channelConnector{registry: reg, protected: h, local: http.NotFoundHandler()})
	defer backend.Close()
	for _, mode := range []string{"stream", "sse"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			endpoint := backend.URL + "/mcp?channel=" + m.Channel
			hc := &http.Client{Transport: dvcAuth{r.token}}
			var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc}
			if mode == "sse" {
				tr = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: hc}
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "retry", Version: "1"}, nil)
			session, err := client.Connect(ctx, tr, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			for _, call := range []*mcp.CallToolParams{
				{Name: "execute_code_operation", Arguments: params("remote")},
				{Name: "get_operation", Arguments: object{"operation_id": remote["operation_id"]}},
			} {
				res, err := session.CallTool(ctx, call)
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(res)
				if !strings.Contains(string(raw), remote["operation_id"].(string)) {
					t.Fatalf("%s", raw)
				}
			}
			path := filepath.Join(h.root, "mcp-"+h.proxy+"-"+r.binding+".token")
			if err := os.Rename(path, path+".revoked"); err != nil {
				t.Fatal(err)
			}
			_, err = session.ListTools(ctx, nil)
			if restore := os.Rename(path+".revoked", path); restore != nil {
				t.Fatal(restore)
			}
			if err == nil {
				t.Fatal("session survived revocation")
			}
		})
	}
	if out, err := reg.j.submit(t.Context(), l, a); err != nil || out["error"] != "request_conflict" || out["result"] != nil {
		t.Fatal(out, err)
	}
	ctx := context.WithValue(t.Context(), protectedReader{}, r)
	if out, err := reg.j.submit(ctx, l, a); err != nil || out["operation_id"] != remote["operation_id"] || out["result"] == nil {
		t.Fatal(out, err)
	}
	if _, err := h.j.db.Exec("UPDATE operations SET expires=1"); err != nil {
		t.Fatal(err)
	}
	if out, err := reg.j.submit(ctx, l, a); err != nil || out["status"] != "result_expired" {
		t.Fatal(out, err)
	}
	a.Code = "Результат = 42;"
	if out, err := reg.j.submit(ctx, l, a); err != nil || out["error"] != "request_conflict" {
		t.Fatal(out, err)
	}
	for _, j := range []*journal{reg.j, h.j} {
		dispatchCount(t, j, "SELECT count(*) FROM operations", 1)
	}
}

type channelMessageClient struct{ token string }

func (c channelMessageClient) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if req.Method == "POST" && req.URL.Query().Has("sessionid") {
		req.URL.Path = "/mcp/message"
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return http.DefaultTransport.RoundTrip(req)
}

func TestChannelSDKHandoffs(t *testing.T) {
	for _, source := range []string{"legacy", "own", "bsp"} {
		t.Run(source, func(t *testing.T) { testChannelHandoffs(t, source) })
	}
}

func TestProtectedSSEReconnectAndRoundTrip(t *testing.T) {
	reg, h := openUnifiedStand(t, t.TempDir())
	m := testHello()
	connectDVC := func() func() {
		m.Attempt = uuid.NewString()
		w := localDVC(t, h)
		gen := boundDVC(t, h, w, m, nil)
		readyDVC(t, h, w, gen)
		*m.Resume = true
		return func() {
			sendDVC(t, w, dClose, object{"generation": gen})
			receiveDVC(t, w, dClosed)
		}
	}
	disconnect := connectDVC()
	backend := httptest.NewServer(channelConnector{registry: reg, protected: h, local: http.NotFoundHandler()})
	defer backend.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "roundtrip", Version: "1"}, nil)
	s, err := client.Connect(ctx, &mcp.SSEClientTransport{
		Endpoint:   backend.URL + "/mcp?channel=" + m.Channel,
		HTTPClient: &http.Client{Transport: dvcAuth{h.routes[m.Channel].token}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	disconnect()
	disconnect = connectDVC()
	if status := catalogCall(t, s, "get_channel_status", object{}); status["transport"] != "rdp_dvc" || status["can_dispatch"] != true {
		t.Fatal("DVC-only reconnect invalidated status", status)
	}
	disconnect()
	// Do not touch s while the file route is active. Returning to DVC
	// must not resurrect the original SSE stream.
	attempt := uuid.NewString()
	if _, why := reg.bind(m.Channel, m.DB, m.Instance, attempt, true, time.Now()); why != "" {
		t.Fatal(why)
	}
	if reg.leave(m.Channel, m.Instance, attempt, reg.receipt(m.Channel, m.Instance, attempt), true) != "released" {
		t.Fatal("release")
	}
	disconnect = connectDVC()
	defer disconnect()
	for _, name := range []string{"get_channel_status", "get_operation", "get_metadata"} {
		if out := catalogCall(t, s, name, object{}); out["error"] != "consumer_changed" {
			t.Fatal("stale request", name, out)
		}
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
	dispatchCount(t, reg.j, "SELECT count(*) FROM file_dispatch", 0)
}

func testChannelHandoffs(t *testing.T, source string) {
	reg, h := openUnifiedStand(t, t.TempDir())
	m := testHello()
	if source != "legacy" {
		m.DB = "v2:" + source + ":" + m.DB + ":" + strings.Repeat("b", 64)
	}
	backend := httptest.NewServer(channelConnector{registry: reg, protected: h, local: http.NotFoundHandler()})
	defer backend.Close()
	endpoint := backend.URL + "/mcp?channel=" + m.Channel
	var hc *http.Client
	var previous []*mcp.ClientSession
	for _, via := range []routeTransport{routeDVC, routeHTTP, routeFile, routeDVC, routeFile, routeHTTP, routeDVC} {
		m.Attempt = uuid.NewString()
		var release func()
		if via == routeDVC {
			w := localDVC(t, h)
			gen := boundDVC(t, h, w, m, nil)
			readyDVC(t, h, w, gen)
			if hc == nil {
				hc = &http.Client{Transport: channelMessageClient{h.routes[m.Channel].token}}
			}
			*m.Resume = true
			release = func() { sendDVC(t, w, dClose, object{"generation": gen}); receiveDVC(t, w, dClosed) }
			if l := reg.lanes[m.Channel]; l != nil && (&channelDirectory{}).list(l)["channel_count"] != 0 {
				t.Fatal("parked route visible")
			}
		} else {
			file := via == routeFile
			if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, file, time.Now()); why != "" {
				t.Fatal(why)
			}
			release = func() {
				if reg.leave(m.Channel, m.Instance, m.Attempt, reg.receipt(m.Channel, m.Instance, m.Attempt), file) != "released" {
					t.Fatal("not released")
				}
			}
		}
		for i, stale := range previous {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			res, err := stale.CallTool(ctx, &mcp.CallToolParams{Name: "get_metadata", Arguments: object{}})
			timedOut := ctx.Err() != nil
			cancel()
			if timedOut {
				t.Fatalf("stale request waited for an executor after handoff to %v", via)
			}
			// Legacy SSE clients may only observe errors sent back on the
			// original event stream. A synchronous POST 404 is not enough.
			if i == 1 && (err != nil || res.IsError) {
				stale.Close()
				t.Fatalf("expected consumer_changed on the SSE stream after handoff to %v: %v", via, err)
			}
			if err == nil && !res.IsError && res.StructuredContent.(object)["result"].(object)["error"] != "consumer_changed" {
				t.Fatalf("stale session after handoff to %v: %v", via, res.StructuredContent)
			}
			stale.Close()
		}
		previous = nil
		for _, tr := range []mcp.Transport{&mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc}, &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: hc}} {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			client := mcp.NewClient(&mcp.Implementation{Name: "stand", Version: "1"}, nil)
			session, err := client.Connect(ctx, tr, nil)
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			tools, err := session.ListTools(ctx, nil)
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			defer session.Close()
			catalog := catalogRoute(t, tools.Tools, h.index, via, false)
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_channel_status", Arguments: object{}})
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			checkCatalogResponse(t, catalog["get_channel_status"], res)
			raw, _ := json.Marshal(res.StructuredContent)
			want := map[routeTransport]string{routeHTTP: "http", routeDVC: "rdp_dvc", routeFile: "file"}[via]
			if !strings.Contains(string(raw), "\"transport\":\""+want+"\"") {
				cancel()
				t.Fatalf("expected %s: %s", want, raw)
			}
			if via == routeDVC {
				if reply, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "request_clock_probe", Arguments: object{}}); err == nil && !reply.IsError {
					cancel()
					t.Fatal("clock probe passed through DVC")
				}
			}
			previous = append(previous, session)
			// The SSE GET lives for the entire Connect context. Cancelling
			// here would only test a closed client, not a live stale session.
			defer cancel()
		}
		release()
	}
}

func TestChannelStorageRollback(t *testing.T) {
	reg, _ := openUnifiedStand(t, t.TempDir())
	m := testHello()
	if _, err := reg.j.db.Exec("CREATE TRIGGER deny_first BEFORE INSERT ON channel_binding WHEN NEW.name='alpha' BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	if _, why := reg.bind("alpha", m.DB, m.Instance, m.Attempt, false, time.Now()); why != "registration_unavailable" {
		t.Fatal(why)
	}
	if reg.owners.localActive("alpha") {
		t.Fatal("failed registration still active")
	}
	if _, why := reg.bind("beta", m.DB, m.Instance, uuid.NewString(), false, time.Now()); why != "" {
		t.Fatal(why)
	}
	if _, err := reg.j.db.Exec("DROP TRIGGER deny_first"); err != nil {
		t.Fatal(err)
	}
	if _, why := reg.bind("alpha", strings.Repeat("b", 64), m.Instance, uuid.NewString(), false, time.Now()); why != "" {
		t.Fatal(why)
	}
}

func TestHTTPRecoveryAcrossResetAndRestart(t *testing.T) {
	for _, mode := range []string{"live", "reset", "restart"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			m := testHello()
			a := lookupArgs{RequestID: "original", Code: "Результат = 42;", ExecutionContext: "server"}
			var id, receipt string
			executions := 0
			check := func(t *testing.T, reg *channelRegistry) {
				l := reg.lanes[m.Channel]
				if mode != "live" {
					state := l.channelStatus()
					if state["reason"] != "reconciliation_required" || state["operation_id"] != id || state["can_dispatch"] != false {
						t.Fatal(state)
					}
					if _, why := reg.bind(m.Channel, m.DB, m.Instance, uuid.NewString(), true, time.Now()); why == "" {
						t.Fatal("changed before reconciliation")
					}
				}
				result := func(lease string) bool { return l.finishFrom(object{"id": id, "success": true, "data": 42}, "", lease) }
				if result(uuid.NewString()) || result("") || !result(receipt) || result(receipt) {
					t.Fatal("invalid receipt handling")
				}
				if got, created, err := reg.j.reserve(l, a, "", nil); err != nil || got != id || created {
					t.Fatal(got, created, err)
				}
				if out, err := reg.j.snapshot(m.Channel, id); err != nil || out["status"] != "succeeded" {
					t.Fatal(out, err)
				}
				if _, why := reg.bind(m.Channel, m.DB, m.Instance, uuid.NewString(), true, time.Now()); why != "" {
					t.Fatal(why)
				}
			}
			t.Run("dispatch", func(t *testing.T) {
				reg, _ := openUnifiedStand(t, root)
				if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, false, time.Now()); why != "" {
					t.Fatal(why)
				}
				l := reg.lanes[m.Channel]
				receipt = reg.receipt(m.Channel, m.Instance, m.Attempt)
				var err error
				id, _, err = reg.j.reserve(l, a, "", nil)
				if err != nil {
					t.Fatal(err)
				}
				cmd := fileJob("execute_code")
				cmd.completed = make(chan struct{})
				cmd.id, cmd.journal = id, reg.j
				l.slot <- struct{}{}
				l.active = cmd
				if _, ok := l.pollForm(t.Context(), "", l.epoch, m.Instance, receipt, true); !ok {
					t.Fatal("missing dispatch")
				}
				executions++
				if mode == "restart" {
					return
				}
				if mode == "reset" {
					if resetForTest(t, l) != "reset_unknown" {
						t.Fatal("reset")
					}
				} else {
					reg.leave(m.Channel, m.Instance, m.Attempt, receipt, false)
				}
				check(t, reg)
			})
			if mode == "restart" {
				t.Run("restore", func(t *testing.T) { reg, _ := openUnifiedStand(t, root); check(t, reg) })
			}
			if executions != 1 {
				t.Fatal(executions)
			}
		})
	}
}

func TestDVCResumeAfterProxyRestart(t *testing.T) {
	root := t.TempDir()
	m := testHello()
	var original object
	args := func() object { return object{"query": "ВЫБРАТЬ 42", "request_id": "restart"} }
	t.Run("lost", func(t *testing.T) {
		_, h := openUnifiedStand(t, root)
		w := localDVC(t, h)
		gen := boundDVC(t, h, w, m, nil)
		readyDVC(t, h, w, gen)
		r := h.routes[m.Channel]
		done := make(chan object, 1)
		go func() { done <- r.invoke(t.Context(), "execute_query", args()) }()
		original = receiveDVC(t, w, dRequest)
		w.pipe.Close()
		if out := <-done; out["status"] != "unknown" {
			t.Fatal(out)
		}
	})
	t.Run("resume", func(t *testing.T) {
		reg, h := openUnifiedStand(t, root)
		r := h.routes[m.Channel]
		if r.status()["reason"] != "reconciliation_required" {
			t.Fatal(r.status())
		}
		if _, why := reg.bind(m.Channel, m.DB, m.Instance, uuid.NewString(), false, time.Now()); why == "" {
			t.Fatal("premature handoff")
		}
		*m.Resume = true
		m.Attempt = uuid.NewString()
		w := localDVC(t, h)
		gen := boundDVC(t, h, w, m, keyDVC(original))
		resume := receiveDVC(t, w, dResume)
		if resume["origin"] != original["origin"] {
			t.Fatal(resume)
		}
		resultDVC(t, w, gen, original, "42")
		readyDVC(t, h, w, gen)
		if got := r.invoke(t.Context(), "execute_query", args()); got["success"] != true {
			t.Fatal(got)
		}
		dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 1)
		sendDVC(t, w, dClose, object{"generation": gen})
		receiveDVC(t, w, dClosed)
		if _, why := reg.bind(m.Channel, m.DB, m.Instance, uuid.NewString(), false, time.Now()); why != "" {
			t.Fatal(why)
		}
	})
}
