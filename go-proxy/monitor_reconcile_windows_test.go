package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Drop an in-memory DVC stream after 1C has reported running. No local
// installation or real operation in an information base is involved.
func offlineMonitorOperation(t *testing.T) (*proxyMonitor, *dvcRoute, string, func()) {
	t.Helper()
	hello := testHello()
	hello.Tools = append(hello.Tools, "execute_code")
	m := testDVCMonitor(t, true, map[string]channelInfo{hello.Channel: {Connection: "rdp_dvc"}, "http": {}})
	m.management = true
	m.actions = map[string]channelAction{"reset": resetAction(), "reconcile": {dvcReviewLocked: (*dvcRoute).reviewLocked}}
	h := testDVCHub(t)
	h.connectMonitor(m)
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, hello, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[hello.Channel]
	sdk := clientDVC(t, h, hello.Channel)
	v, err := sdk.CallTool(t.Context(), &mcp.CallToolParams{Name: "execute_code_operation", Arguments: object{
		"request_id": "private-request", "code": "private-code", "wait_timeout_ms": 0}})
	if err != nil || v.IsError {
		t.Fatal(err, v)
	}
	req := receiveDVC(t, w, dRequest)
	event := keyDVC(req)
	event["generation"], event["state"] = gen, "running"
	sendDVC(t, w, dState, event)
	sendDVC(t, w, dPing, object{"generation": gen, "nonce": hello.Attempt})
	receiveDVC(t, w, dPong)
	r.mu.Lock()
	stopped := r.active.stopped
	_, allowed := m.stateLocked(actionTarget{route: r}, "reconcile", time.Now())
	r.mu.Unlock()
	if allowed {
		t.Fatal("connected operation offered for review")
	}
	w.pipe.Close()
	<-stopped
	id := req["operation_id"].(string)
	return m, r, id, func() {
		t.Helper()
		*hello.Resume, hello.Attempt = true, uuid.NewString()
		hello.Caps = append(hello.Caps, "recovery_v1")
		w = localDVC(t, h)
		gen = boundDVC(t, h, w, hello, nil)
		readyDVC(t, h, w, gen)
		for until := time.Now().Add(4 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
			calls := readMonitor(t, m.history, "log", nil)["calls"].([]callRecord)
			if len(calls) != 1 || calls[0].DeliveryStatus != "reconciled" {
				continue
			}
			if c := calls[0]; c.Operation != id || c.OperationState != "unknown" || c.ExecutionOutcome != "unknown" || c.ResultReason != "reconciled_unknown" {
				t.Fatal("wrong reconciled card", c)
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM operations", 1)
			return
		}
		t.Fatal("original call was not updated after reconnection")
	}
}

func TestMonitorReconcileAccess(t *testing.T) {
	m, r, id, reconnect := offlineMonitorOperation(t)
	m.token, m.expires = "fixture", time.Now().Add(time.Minute)
	post := func(data object, credential string, want int) object {
		t.Helper()
		body, _ := json.Marshal(data)
		req := httptest.NewRequest("POST", "http://"+m.host+"/ui/reconcile", strings.NewReader(string(body)))
		req.Header.Set("Origin", "http://"+m.host)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+credential)
		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("expected %d got %d", want, rec.Code)
		}
		for _, s := range []string{r.token, r.binding, r.principal, r.db, "private-"} {
			if strings.Contains(rec.Body.String(), s) {
				t.Fatal("private field in review")
			}
		}
		var result object
		_ = json.Unmarshal(rec.Body.Bytes(), &result)
		return result
	}
	preview := func() object {
		t.Helper()
		p := post(object{"channel": r.name}, "fixture", 200)
		if p["operation_id"] != id || p["database_id"] != nil {
			t.Fatal("wrong preview")
		}
		return object{"channel": r.name, "confirmation": p["confirmation"], "operation_id": id,
			"execution_stopped": true, "data_verified": true, "outcome_unknown": true}
	}
	post(object{"channel": r.name}, "invalid", 401)
	post(object{"channel": "hidden"}, "fixture", 404)
	post(object{"channel": "http"}, "fixture", 404)
	m.management = false
	post(object{"channel": r.name}, "fixture", 403)
	m.management = true
	for _, key := range []string{"execution_stopped", "data_verified", "outcome_unknown", "operation_id"} {
		p := preview()
		old := p[key]
		delete(p, key)
		post(p, "fixture", 409)
		p[key] = old
		post(p, "fixture", 409)
	}
	p := preview()
	p["operation_id"] = uuid.NewString()
	post(p, "fixture", 409)
	p = preview()
	r.mu.Lock()
	r.revision++
	r.mu.Unlock()
	post(p, "fixture", 409)
	p = preview()
	r.mu.Lock()
	binding := r.binding
	r.binding = uuid.NewString()
	r.mu.Unlock()
	post(p, "fixture", 409)
	r.mu.Lock()
	r.binding = binding
	r.mu.Unlock()
	p = preview()
	key := p["confirmation"].(string)
	stale := m.previews[key]
	stale.expires = time.Now().Add(-time.Minute)
	m.previews[key] = stale
	post(p, "fixture", 409)
	p = preview()
	if post(p, "fixture", 200)["outcome"] != "reviewed" {
		t.Fatal("missing result")
	}
	post(p, "fixture", 409)
	post(object{"channel": r.name}, "fixture", 409)
	var count int
	if err := m.history.db.QueryRow("SELECT count(*) FROM channel_actions WHERE action='reconcile' AND outcome='reviewed'").Scan(&count); err != nil || count != 1 {
		t.Fatal(err, count)
	}
	if v := r.snapshot(id); v["status"] != "unknown" || v["operation_id"] != id {
		t.Fatal("reconciliation changed execution", v)
	}
	dispatchCount(t, r.h.j, "SELECT count(*) FROM operations", 1)
	reconnect()
}

func TestMonitorReconcileBrowser(t *testing.T) {
	if os.Getenv("TOOLKIT_READINESS_BROWSER") != "1" {
		t.Skip("optional Chrome check")
	}
	m, r, id, reconnect := offlineMonitorOperation(t)
	srv := httptest.NewUnstartedServer(m)
	m.host = srv.Listener.Addr().String()
	srv.Start()
	t.Cleanup(srv.Close)
	cmd := exec.CommandContext(t.Context(), "node", "verify_reconcile.cjs", srv.URL, id)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if r.status()["can_dispatch"] != false || r.snapshot(id)["status"] != "unknown" {
		t.Fatal("review started a command or altered its outcome")
	}
	dispatchCount(t, r.h.j, "SELECT count(*) FROM operations", 1)
	reconnect()
	cmd = exec.CommandContext(t.Context(), "node", "verify_reconcile.cjs", srv.URL, id, "restored")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
