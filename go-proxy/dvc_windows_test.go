package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testDVCHub(t *testing.T) *dvcHub {
	t.Helper()
	idx, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultSettings()
	cfg.journal = filepath.Join(t.TempDir(), "operations.sqlite3")
	h, err := openDVC(cfg, &sync.Mutex{}, map[string]*lane{}, nil, idx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.j.close)
	return h
}

func localDVC(t *testing.T, h *dvcHub) *dvcWire {
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() { defer close(done); defer a.Close(); h.serve(t.Context(), a) }()
	t.Cleanup(func() { b.Close(); <-done })
	return &dvcWire{pipe: b, lim: dvcMax}
}
func testHello() dvcHello {
	zero := 0
	resume := false
	return dvcHello{Minor: &zero, Caps: dvcCaps, Required: dvcCaps, Limits: dvcMax, Tools: []string{"execute_query", "get_metadata"},
		Binding: uuid.NewString(), Principal: uuid.NewString(), DB: strings.Repeat("a", 64), Channel: "test-a", Session: uuid.NewString(), Instance: uuid.NewString(), Attempt: uuid.NewString(), Resume: &resume}
}
func receiveDVC(t *testing.T, w *dvcWire, want byte) object {
	t.Helper()
	kind, b, err := w.read(time.Now().Add(8 * time.Second))
	if err != nil || kind != want {
		t.Fatalf("expected %d, received %d: %s (%v)", want, kind, b, err)
	}
	var v object
	if err = json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}
func sendDVC(t *testing.T, w *dvcWire, kind byte, v any) {
	t.Helper()
	if err := w.send(kind, v); err != nil {
		t.Fatal(err)
	}
}
func boundDVC(t *testing.T, h *dvcHub, w *dvcWire, m dvcHello, pending object) string {
	t.Helper()
	sendDVC(t, w, dHello, m)
	welcome := receiveDVC(t, w, dWelcome)
	if welcome["binding_id"] != m.Binding || welcome["attempt"] != m.Attempt || welcome["proxy_id"] != h.proxy {
		t.Fatal("wrong welcome")
	}
	gen := welcome["generation"].(string)
	b := object{"binding_id": m.Binding, "generation": gen, "proxy_id": h.proxy}
	if pending != nil {
		b["pending"] = pending
	}
	sendDVC(t, w, dBound, b)
	return gen
}
func readyDVC(t *testing.T, h *dvcHub, w *dvcWire, gen string) {
	t.Helper()
	if receiveDVC(t, w, dSynced)["generation"] != gen {
		t.Fatal("stale sync")
	}
	sendDVC(t, w, dReady, object{"generation": gen})
	nonce := uuid.NewString()
	sendDVC(t, w, dPing, object{"generation": gen, "nonce": nonce})
	if receiveDVC(t, w, dPong)["nonce"] != nonce {
		t.Fatal("wrong pong")
	}
}
func keyDVC(req object) object {
	return object{"operation_id": req["operation_id"], "origin": req["origin"], "fp": req["fp"], "delivery_id": req["delivery_id"]}
}
func resultDVC(t *testing.T, w *dvcWire, gen string, req object, value string) object {
	t.Helper()
	resp := sendResultDVC(t, w, gen, req, value)
	ack := receiveDVC(t, w, dAck)
	if ack["digest"] != resp["digest"] || ack["operation_id"] != req["operation_id"] || ack["generation"] != gen {
		t.Fatal("wrong ACK")
	}
	return resp
}

func sendResultDVC(t *testing.T, w *dvcWire, gen string, req object, value string) object {
	t.Helper()
	resp := keyDVC(req)
	resp["generation"] = gen
	body := object{"id": req["operation_id"], "success": true, "data": []object{{"Ответ": value}}}
	raw, _ := json.Marshal(body)
	resp["digest"] = fmt.Sprintf("%x", sha256.Sum256(raw))
	resp["body"] = body
	sendDVC(t, w, dResult, resp)
	return resp
}

type dvcAuth struct{ token string }

func (a dvcAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+a.token)
	return http.DefaultTransport.RoundTrip(r)
}
func clientDVC(t *testing.T, h *dvcHub, name string) *mcp.ClientSession {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.route(r.URL.Query().Get("channel"), w, r) {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(backend.Close)
	endpoint := backend.URL + "/mcp?channel=" + name
	res, e := http.Get(endpoint)
	if e != nil {
		t.Fatal(e)
	}
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatal("unexpected access without a credential")
	}
	cli := mcp.NewClient(&mcp.Implementation{Name: "dvc-test", Version: "1"}, nil)
	s, e := cli.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &http.Client{Transport: dvcAuth{h.routes[strings.ToLower(name)].token}}}, nil)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func runSeriesDVC(t *testing.T, h *dvcHub, w *dvcWire, n int) {
	t.Helper()
	m := testHello()
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	sdk := clientDVC(t, h, m.Channel)
	for i := 0; i < n; i++ {
		tool := "execute_query"
		args := object{"query": "ВЫБРАТЬ 42 КАК Ответ"}
		value := fmt.Sprint(i)
		if i == n-2 {
			args["query"] = strings.Repeat("а", 16000)
			value = strings.Repeat("я", 50000)
		}
		if i == n-1 {
			tool = "get_metadata"
			args = object{}
		}
		done := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			result, err := sdk.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
			if err == nil {
				b, _ := json.Marshal(result.StructuredContent)
				if result.IsError || !bytes.Contains(b, []byte(`"Ответ":"`+value+`"`)) {
					err = fmt.Errorf("SDK response: %.180s", b)
				}
			}
			done <- err
		}()
		req := receiveDVC(t, w, dRequest)
		job := req["job"].(object)
		if job["id"] != req["operation_id"] || job["tool"] != tool || req["origin"] != gen {
			t.Fatal("bad dispatch")
		}
		resultDVC(t, w, gen, req, value)
		readyDVC(t, h, w, gen)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
	var count int
	if err := h.j.db.QueryRow("SELECT count(*) FROM dvc_delivery WHERE digest IS NOT NULL").Scan(&count); err != nil || count != n {
		t.Fatalf("receipts %d, want %d: %v", count, n, err)
	}
}
func TestDVCSeries(t *testing.T) { h := testDVCHub(t); runSeriesDVC(t, h, localDVC(t, h), 45) }

func TestDVCReturn(t *testing.T) {
	h := testDVCHub(t)
	m := testHello()
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[m.Channel]
	done := make(chan object, 1)
	request := func(q string) object { return object{"query": q, "request_id": "same"} }
	go func() { done <- r.invoke(t.Context(), "execute_query", request("ВЫБРАТЬ 42")) }()
	req := receiveDVC(t, w, dRequest)
	if v := r.invoke(t.Context(), "execute_query", request("ВЫБРАТЬ 1")); v["error"] != "request_conflict" {
		t.Fatal(v)
	}
	if v := r.invoke(t.Context(), "execute_query", request("ВЫБРАТЬ 42")); v["error"] != "operation_pending" {
		t.Fatal(v)
	}
	if v := r.invoke(t.Context(), "get_operation_by_request_id", object{"request_id": "same"}); v["operation_id"] != req["operation_id"] {
		t.Fatal(v)
	}
	key := keyDVC(req)
	w.pipe.Close()
	if reply := <-done; reply["status"] != "unknown" || reply["operation_id"] != req["operation_id"] {
		t.Fatal(reply)
	}
	*m.Resume = true
	// A saved response before the disconnect. Never re-send REQUEST.
	for i := 0; i < 2; i++ {
		m.Attempt = uuid.NewString()
		w = localDVC(t, h)
		gen2 := boundDVC(t, h, w, m, key)
		if gen2 == gen {
			t.Fatal("generation reused")
		}
		resume := receiveDVC(t, w, dResume)
		if resume["origin"] != gen || resume["generation"] != gen2 {
			t.Fatal(resume)
		}
		resultDVC(t, w, gen2, req, "42")
		readyDVC(t, h, w, gen2)
		r.mu.Lock()
		closed := r.active.stopped
		r.mu.Unlock()
		w.pipe.Close()
		<-closed
	}
	if v := r.invoke(t.Context(), "get_operation_by_request_id", object{"request_id": "same"}); v["operation_id"] != req["operation_id"] || v["status"] != "succeeded" {
		t.Fatal(v)
	}
	if v := r.invoke(t.Context(), "execute_query", request("ВЫБРАТЬ 42")); v["success"] != true {
		t.Fatal(v)
	}
	var count int
	if err := h.j.db.QueryRow("SELECT count(*) FROM operations").Scan(&count); err != nil || count != 1 {
		t.Fatal(err, count)
	}
}

func TestDVCFallbackAfterDisconnect(t *testing.T) {
	for _, lostAck := range []bool{false, true} {
		t.Run(fmt.Sprintf("lostAck=%t", lostAck), func(t *testing.T) {
			root := t.TempDir()
			reg := testRegistry(t, root, nil)
			idx, err := loadCatalog()
			if err != nil {
				t.Fatal(err)
			}
			cfg := defaultSettings()
			cfg.journal = filepath.Join(root, "operations.sqlite3")
			h, err := openDVC(cfg, reg.router, reg.lanes, reg, idx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(h.j.close)
			m := testHello()
			w := localDVC(t, h)
			gen := boundDVC(t, h, w, m, nil)
			readyDVC(t, h, w, gen)
			r := h.routes[m.Channel]
			r.mu.Lock()
			closed := r.active.stopped
			r.mu.Unlock()
			invoke := func() object {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				return r.invoke(ctx, "execute_query", object{"request_id": "original", "query": "ВЫБРАТЬ 42"})
			}
			done := make(chan object, 1)
			go func() { done <- invoke() }()
			req := receiveDVC(t, w, dRequest)
			if lostAck {
				// net.Pipe has no buffer. Close without reading the ACK after durable save.
				sendResultDVC(t, w, gen, req, "42")
				if got := <-done; got["success"] != true {
					t.Fatal(got)
				}
			}
			w.pipe.Close()
			<-closed
			if !lostAck {
				if got := <-done; got["status"] != "unknown" {
					t.Fatal(got)
				}
			}
			for _, name := range []string{m.Channel, strings.ToUpper(m.Channel)} {
				if _, reason := reg.bind(name, m.DB, m.Instance, uuid.NewString(), true, time.Now()); reason != "channel_conflict" {
					t.Fatal(name, reason)
				}
			}
			if _, reason := reg.bind("stand-files", m.DB, m.Instance, uuid.NewString(), true, time.Now()); reason != "" {
				t.Fatal(reason)
			}
			if lostAck {
				*m.Resume = true
				m.Attempt = uuid.NewString()
				w = localDVC(t, h)
				next := boundDVC(t, h, w, m, keyDVC(req))
				resume := receiveDVC(t, w, dResume)
				if resume["operation_id"] != req["operation_id"] || next == gen {
					t.Fatal(resume)
				}
				resultDVC(t, w, next, req, "42")
				readyDVC(t, h, w, next)
			}
			replay := invoke()
			if lostAck && replay["success"] != true || !lostAck && replay["status"] != "unknown" {
				t.Fatal(replay)
			}
			if snap := r.invoke(t.Context(), "get_operation_by_request_id", object{"request_id": "original"}); snap["operation_id"] != req["operation_id"] {
				t.Fatal(snap)
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 1)
			dispatchCount(t, reg.j, "SELECT count(*) FROM operations", 0)
			dispatchCount(t, reg.j, "SELECT count(*) FROM file_dispatch", 0)
		})
	}
}

func TestDVCDisabledFallback(t *testing.T) {
	root := filepath.Join(t.TempDir(), "stand #67")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := defaultSettings()
	cfg.journal = filepath.Join(root, "operations.sqlite3")
	if err := cfg.reserveDormantDVC(); err != nil || cfg.dormantDVC != nil {
		t.Fatal("fresh profile", err)
	}
	idx, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	h, err := openDVC(cfg, &sync.Mutex{}, map[string]*lane{}, nil, idx)
	if err != nil {
		t.Fatal(err)
	}
	m := testHello()
	m.Tools = append(m.Tools, "execute_code")
	t.Run("interrupted write", func(t *testing.T) {
		t.Cleanup(h.j.close)
		w := localDVC(t, h)
		gen := boundDVC(t, h, w, m, nil)
		readyDVC(t, h, w, gen)
		r := h.routes[m.Channel]
		r.mu.Lock()
		stopped := r.active.stopped
		r.mu.Unlock()
		snap := r.invoke(t.Context(), "execute_code_operation", object{
			"request_id": "write", "code": "Результат = 42;", "wait_timeout_ms": json.Number("0"),
		})
		if snap["status"] != "queued" || receiveDVC(t, w, dRequest)["operation_id"] != snap["operation_id"] {
			t.Fatal(snap)
		}
		w.pipe.Close()
		<-stopped
		dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE state='unknown'", 1)
	})
	cfg.Channels = []string{strings.ToUpper(m.Channel)}
	if err := cfg.reserveDormantDVC(); err == nil {
		t.Fatal("configured file channel reused a DVC name")
	}
	cfg.Channels = nil
	if err := cfg.reserveDormantDVC(); err != nil {
		t.Fatal(err)
	}
	reg := testRegistry(t, root, nil)
	reg.mu.Lock()
	reg.cfg.dormantDVC = cfg.dormantDVC
	reg.mu.Unlock()
	for _, file := range []bool{false, true} {
		if _, reason := reg.bind(m.Channel, m.DB, m.Instance, uuid.NewString(), file, time.Now()); reason != "channel_conflict" {
			t.Fatal("registration reused a DVC name", reason)
		}
	}
	if _, reason := reg.bind("stand-files", m.DB, m.Instance, uuid.NewString(), true, time.Now()); reason != "" {
		t.Fatal(reason)
	}
	dispatchCount(t, reg.j, "SELECT count(*) FROM file_dispatch", 0)
}

func TestDVCRouteGuards(t *testing.T) {
	h := testDVCHub(t)
	reject := func(m dvcHello, reason string) {
		t.Helper()
		other := localDVC(t, h)
		sendDVC(t, other, dHello, m)
		if v := receiveDVC(t, other, dError); v["code"] != reason {
			t.Fatal(v)
		}
	}
	m := testHello()
	m.Required = []string{"future"}
	reject(m, "missing_capability")
	m.Required = dvcCaps
	*m.Minor = 1
	reject(m, "incompatible_version")
	*m.Minor = 0
	*m.Resume = true
	reject(m, "access_denied")
	*m.Resume = false
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	*m.Resume = true
	m.Attempt = uuid.NewString()
	reject(m, "channel_busy")
	for _, field := range []string{"principal", "database", "binding", "channel"} {
		changed := m
		switch field {
		case "principal":
			changed.Principal = uuid.NewString()
		case "database":
			changed.DB = strings.Repeat("b", 64)
		case "binding":
			changed.Binding = uuid.NewString()
		case "channel":
			changed.Channel = "TEST-A"
		}
		reject(changed, "access_denied")
	}
	other := testHello()
	other.Channel = "test-b"
	other.DB = strings.Repeat("d", 64)
	w2 := localDVC(t, h)
	g2 := boundDVC(t, h, w2, other, nil)
	readyDVC(t, h, w2, g2)
	r := h.routes[m.Channel]
	if v := r.invoke(t.Context(), "execute_query", object{"query": strings.Repeat("x", 1<<20)}); v["error"] != "message_too_large" {
		t.Fatal(v)
	}
	if v := r.invoke(t.Context(), "execute_code", object{}); v["error"] != "tool_unavailable" {
		t.Fatal(v)
	}
	sendDVC(t, w, dPing, object{"generation": g2, "nonce": uuid.NewString()})
	if v := receiveDVC(t, w, dError); v["code"] != "stale_generation" {
		t.Fatal(v)
	}
	sendDVC(t, w2, dPing, object{"generation": g2, "nonce": uuid.NewString()})
	receiveDVC(t, w2, dPong)
	for _, path := range []string{"/1c/poll", "/1c/result", "/api/execute_query", "/mcp/message"} {
		recorder := httptest.NewRecorder()
		if !h.route(m.Channel, recorder, httptest.NewRequest("GET", path, nil)) || recorder.Code != 404 {
			t.Fatal(path)
		}
	}
}
func TestDVCLateResult(t *testing.T) {
	h := testDVCHub(t)
	w := localDVC(t, h)
	m := testHello()
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[m.Channel]
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reply := make(chan object, 1)
	go func() {
		reply <- r.invoke(ctx, "execute_query", object{"query": "ВЫБРАТЬ 42", "request_id": "late"})
	}()
	req := receiveDVC(t, w, dRequest)
	cancel()
	if got := <-reply; got["operation_id"] != req["operation_id"] || got["error"] != "timeout" {
		t.Fatal(got)
	}
	resultDVC(t, w, gen, req, "42")
	readyDVC(t, h, w, gen)
	snap := r.invoke(t.Context(), "get_operation_by_request_id", object{"request_id": "late"})
	if snap["status"] != "succeeded" || snap["operation_id"] != req["operation_id"] {
		t.Fatal(snap)
	}
	// Expiring the late reply must not free its request key, even under pressure.
	if _, err := h.j.db.Exec("UPDATE operations SET expires=unixepoch()-1 WHERE id=?", req["operation_id"]); err != nil {
		t.Fatal(err)
	}
	if _, err := h.j.sweep(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.j.db.Exec("PRAGMA max_page_count=512"); err != nil {
		t.Fatal(err)
	}
	if err := h.j.refresh(); err != nil || h.j.report()["state"] != "full" {
		t.Fatal(err, h.j.report())
	}
	limited, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	repeat := r.invoke(limited, "execute_query", object{"query": "ВЫБРАТЬ 42", "request_id": "late"})
	if repeat["status"] != "result_expired" || repeat["operation_id"] != req["operation_id"] || repeat["result"] != nil {
		t.Fatal(repeat)
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 1)
}
func TestDVCProtocolFields(t *testing.T) {
	for _, raw := range []string{`{"Generation":"abc"}`, `{"generation":"x","body":{}}`, `{"generation":null}`} {
		if dvcShape(dReady, []byte(raw)) {
			t.Fatal(raw)
		}
	}
	data, err := os.ReadFile("../openspec/changes/archive/2026-12-23-uskorenie-obmena-mcp-cherez-rdp/tasks/TASK-065/evidence/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors map[string][]struct {
		Src, Header string
		Payload     json.RawMessage
	}
	if err = json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, series := range vectors {
		for _, v := range series {
			if v.Src != "T" {
				continue
			}
			var kind byte
			if _, err := fmt.Sscanf(v.Header[10:12], "%x", &kind); err != nil {
				t.Fatal(err)
			}
			if !dvcJSON(v.Payload) || !dvcShape(kind, v.Payload) {
				t.Fatalf("invalid T vector %d", kind)
			}
		}
	}
}
func TestDVCCloseFromProxy(t *testing.T) {
	h := testDVCHub(t)
	a, b := net.Pipe()
	defer b.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &dvcWire{pipe: b, lim: dvcMax}
	done := make(chan struct{})
	go func() { defer close(done); defer a.Close(); h.serve(ctx, a) }()
	gen := boundDVC(t, h, w, testHello(), nil)
	readyDVC(t, h, w, gen)
	cancel()
	if receiveDVC(t, w, dClose)["generation"] != gen {
		t.Fatal("CLOSE: wrong generation")
	}
	sendDVC(t, w, dClosed, object{"generation": gen})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("DVC worker did not exit")
	}
}

func TestDVCBindingPersistence(t *testing.T) {
	cfg := defaultSettings()
	cfg.journal = filepath.Join(t.TempDir(), "operations.sqlite3")
	idx, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	var proxy, token string
	m := testHello()
	for i := 0; i < 2; i++ {
		h, e := openDVC(cfg, &sync.Mutex{}, map[string]*lane{}, nil, idx)
		if e != nil {
			t.Fatal(e)
		}
		if i == 0 {
			proxy = h.proxy
		} else if h.proxy != proxy {
			t.Fatal("lost proxy profile")
		}
		m.Attempt = uuid.NewString()
		*m.Resume = i > 0
		w := localDVC(t, h)
		gen := boundDVC(t, h, w, m, nil)
		readyDVC(t, h, w, gen)
		r := h.routes[m.Channel]
		if i == 0 {
			token = r.token
		} else if r.token != token {
			t.Fatal("binding credential changed on restart")
		}
		r.mu.Lock()
		stopped := r.active.stopped
		r.mu.Unlock()
		w.pipe.Close()
		<-stopped
		h.j.close()
	}
}
func TestDVCBindingAccess(t *testing.T) {
	h := testDVCHub(t)
	a, b := testHello(), testHello()
	b.Channel = "test-b"
	// Same database, distinct terminal principals and sessions.
	for _, m := range []dvcHello{a, b} {
		w := localDVC(t, h)
		readyDVC(t, h, w, boundDVC(t, h, w, m, nil))
	}
	ra, rb := h.routes[a.Channel], h.routes[b.Channel]
	if ra.token == rb.token || ra.token == "" {
		t.Fatal("shared credential")
	}
	for _, r := range []*dvcRoute{ra, rb} {
		other := ra
		if r == ra {
			other = rb
		}
		for _, headers := range [][]string{{}, {"Bearer " + other.token}, {"Bearer " + r.token, "Bearer " + other.token}} {
			req := httptest.NewRequest("GET", "/mcp", nil)
			req.Header["Authorization"] = headers
			rec := httptest.NewRecorder()
			if !h.route(r.name, rec, req) || rec.Code != 404 {
				t.Fatal("unexpected access")
			}
		}
	}
	alias := a
	alias.Channel = "alias"
	w := localDVC(t, h)
	sendDVC(t, w, dHello, alias)
	if receiveDVC(t, w, dError)["code"] != "access_denied" {
		t.Fatal("binding reused")
	}
	if !ra.ready || !rb.ready {
		t.Fatal("original route disrupted")
	}
}
func TestDVCBoundaries(t *testing.T) {
	for _, raw := range []string{`{"x":1,"x":2}`, `{"x":"\udfff"}`, `{"x":"\ud800"}`, `{"x":1}{}`} {
		if dvcJSON([]byte(raw)) {
			t.Fatal(raw)
		}
	}
	if !dvcJSON([]byte(`{"x":"\ud800\udc00"}`)) {
		t.Fatal("valid pair")
	}
	for _, offset := range []int{0, 4, 5, 7, 11, 15, 19, 23} {
		a, b := net.Pipe()
		w := dvcWire{pipe: b, lim: dvcMax}
		var frame [24]byte
		copy(frame[:], "MCPD")
		frame[4] = 1
		frame[5] = dHello
		binary.BigEndian.PutUint32(frame[8:], 1)
		binary.BigEndian.PutUint32(frame[12:], 2)
		binary.BigEndian.PutUint32(frame[20:], 2)
		frame[offset] ^= 1
		go func() { a.Write(frame[:]); a.Close() }()
		_, _, err := w.read(time.Now().Add(time.Second))
		b.Close()
		if err == nil {
			t.Fatal("accepted malformed header", offset)
		}
	}
}

// Exercise the real frame encoder and reader at both sides of each ceiling.
// The RESULT wire ceiling includes 4096 bytes reserved for its envelope.
func TestDVCWireCeilings(t *testing.T) {
	h := testDVCHub(t)
	for _, kind := range []byte{dPing, dRequest, dResult} {
		limit := dvcMax.limit(kind)
		for _, size := range []int{limit - 1, limit, limit + 1} {
			a, b := net.Pipe()
			writer := dvcWire{pipe: a, lim: dvcMax}
			reader := dvcWire{pipe: b, lim: dvcMax, memory: &h.memory}
			raw := []byte(`{"x":"` + strings.Repeat("x", size-8) + `"}`)
			done := make(chan error, 1)
			go func() { defer a.Close(); done <- writer.write(kind, raw) }()
			got, body, err := reader.read(time.Now().Add(10 * time.Second))
			b.Close()
			sent := <-done
			if size > limit {
				if sent != errDVCSize || err == nil {
					t.Fatalf("accepted kind=%d size=%d: %v %v", kind, size, sent, err)
				}
			} else if err != nil || sent != nil || got != kind || !bytes.Equal(raw, body) {
				t.Fatalf("kind=%d size=%d: %v %v", kind, size, sent, err)
			}
			if h.memory.Load() != 0 {
				t.Fatal("assembly reservation leaked")
			}
		}
	}
}

func TestDVCReleasePartialResult(t *testing.T) {
	h := testDVCHub(t)
	for i := 0; i < 32; i++ {
		a, b := net.Pipe()
		reader := dvcWire{pipe: b, lim: dvcMax, memory: &h.memory}
		var header [24]byte
		copy(header[:], "MCPD")
		header[4], header[5] = 1, dResult
		total := dvcMax.limit(dResult)
		binary.BigEndian.PutUint32(header[8:], 1)
		binary.BigEndian.PutUint32(header[12:], uint32(total))
		binary.BigEndian.PutUint32(header[20:], uint32(dvcMax.Fragment))
		done := make(chan error, 1)
		go func() { _, _, err := reader.read(time.Now().Add(5 * time.Second)); done <- err }()
		// Once the first byte of payload has been consumed the reservation exists.
		a.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, err := a.Write(append(header[:], 1))
		used := h.memory.Load()
		a.Close()
		fail := <-done
		b.Close()
		if err != nil || used != int64(total) || fail == nil || h.memory.Load() != 0 {
			t.Fatalf("iteration %d: reserved=%d, left=%d, write=%v read=%v", i, used, h.memory.Load(), err, fail)
		}
	}
}

type dvcMock struct {
	io.Reader
	io.WriteCloser
}

func (dvcMock) SetReadDeadline(time.Time) error  { return nil }
func (dvcMock) SetWriteDeadline(time.Time) error { return nil }

// Built as toolkit-proxy.exe beside the mock and its paired DLL by test.cmd.
// The production peer policy has no config switch for accepting this host.
func TestDVCPlugin(t *testing.T) {
	if os.Getenv("TOOLKIT_DVC_TEST") != "1" {
		t.Skip("run native_components/MCPRdpPlugin/test.cmd")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(exe)
	h := testDVCHub(t)
	l, err := newDVCListener()
	if err != nil {
		t.Fatal(err)
	}
	mock := filepath.Join(dir, "dvc-host.exe")
	if !l.client(filepath.Join(os.Getenv("SystemRoot"), "System32", "mstsc.exe")) {
		t.Fatal("installed mstsc.exe failed signature check")
	}
	if l.client(mock) {
		t.Fatal("production policy accepted mock")
	}
	l.client = func(path string) bool { return strings.EqualFold(path, mock) }
	l.name += "-stand"
	first, err := l.create(true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- l.serve(ctx, first, h.serve) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	cmd := exec.CommandContext(ctx, mock)
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	runSeriesDVC(t, h, &dvcWire{pipe: dvcMock{stdout, stdin}, lim: dvcMax}, 50)
}

func TestProtectedChannelRevocation(t *testing.T) {
	for _, mode := range []string{"stream", "sse"} {
		t.Run(mode, func(t *testing.T) {
			h := testDVCHub(t)
			m := testHello()
			w := localDVC(t, h)
			boundDVC(t, h, w, m, nil)
			r := h.routes[m.Channel]
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !h.route(req.URL.Query().Get("channel"), w, req) {
					http.NotFound(w, req)
				}
			}))
			defer backend.Close()
			endpoint := backend.URL + "/mcp?channel=" + m.Channel
			hc := &http.Client{Transport: dvcAuth{r.token}}
			var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc}
			if mode == "sse" {
				tr = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: hc}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			session, err := client.Connect(ctx, tr, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if _, err = session.ListTools(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if err = os.Remove(filepath.Join(h.root, "mcp-"+h.proxy+"-"+m.Binding+".token")); err != nil {
				t.Fatal(err)
			}
			if _, err = session.ListTools(ctx, nil); err == nil {
				t.Fatal("session survived revocation")
			}
		})
	}
}
