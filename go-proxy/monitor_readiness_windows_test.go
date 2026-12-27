package main

import (
	"encoding/json"
	"maps"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestReadinessDVCPassiveVersion(t *testing.T) {
	h := testDVCHub(t)
	w := localDVC(t, h)
	m := testHello()
	m.Caps = append(slices.Clone(m.Caps), "monitor_details", "status_version_v1")
	sendDVC(t, w, dHello, m)
	welcome := receiveDVC(t, w, dWelcome)
	caps := welcome["caps"].([]any)
	if !slices.Contains(caps, any("status_version_v1")) || slices.Contains(caps, any("monitor_details")) {
		t.Fatal(caps)
	}
	gen := welcome["generation"].(string)
	fields := detailsFixture()
	fields["build"] = "26.D24.L50"
	sendDVC(t, w, dBound, object{"binding_id": m.Binding, "generation": gen, "proxy_id": h.proxy, "details": fields})
	readyDVC(t, h, w, gen)
	r := h.routes[m.Channel]
	sdk := clientDVC(t, h, m.Channel)
	status := func() object {
		t.Helper()
		reply, err := sdk.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_channel_status", Arguments: object{}})
		if err != nil || reply.IsError {
			t.Fatal(err, reply)
		}
		return reply.StructuredContent.(object)["result"].(object)
	}
	for i := 0; i < 2; i++ {
		v := status()
		f := v["instances"].([]any)[0].(object)
		if v["transport_contact"].(object)["state"] != "fresh" || v["form_contact"].(object)["state"] != "unknown" || v["can_dispatch"] != true || f["fresh"] != false {
			t.Fatal("a DVC heartbeat must not refresh the 1C form", v)
		}
		if f["version_known"] != true || f["epf_version"] != fields["build"] || f["platform_version"] != fields["platform_version"] || f["release"] != fields["release"] ||
			f["base"] != nil || f["client_ips"] != nil || f["client_host"] != nil || f["configuration"] != nil {
			t.Fatal(f)
		}
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM operations", 0)
	if err := h.j.refresh(); err != nil {
		t.Fatal(err)
	}
	sample := journalView(h.j, time.Now())
	if sample["freshness"] != "fresh" || sample["reserved_bytes"] != int64(0) || sample["reserved_limit_bytes"] != payloadLimit ||
		sample["read_limit_per_channel"] != readLimitPerChannel || sample["read_bytes_per_channel"] != readBytesPerChannel {
		t.Fatal(sample)
	}
	r.mu.Lock()
	r.active.formSeen = time.Now().Add(-2 * registrationTTL)
	r.mu.Unlock()
	r.contact(time.Now())
	if got := r.monitorView()["form_contact"].(object)["state"]; got != "stale" {
		t.Fatal(got)
	}
	// Same binding and SDK session, now with a pre-status_version_v1 client.
	// A successful reconnect must not resurrect the previous build or contact.
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
	*m.Resume, m.Attempt, m.Caps = true, uuid.NewString(), dvcCaps
	w = localDVC(t, h)
	gen = boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	v := status()
	f := v["instances"].([]any)[0].(object)
	if f["version_known"] != false || f["epf_version"] != nil || f["platform_version"] != nil || f["release"] != nil ||
		f["fresh"] != false || v["form_contact"].(object)["state"] != "unknown" || v["transport_contact"].(object)["state"] != "fresh" {
		t.Fatal("stale diagnostics after reconnect", v)
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
}

func TestReadinessPassiveHTTP(t *testing.T) {
	l := newLane("http")
	l.available.Store(true)
	l.lastSeen = time.Now().Add(-2 * registrationTTL)
	v := l.channelStatus()
	if v["form_contact"].(object)["state"] != "stale" || v["can_dispatch"] != false || v["dispatch_reason"] != "consumer_unavailable" {
		t.Fatal(v)
	}
	l.lastSeen = time.Now()
	l.pendingAdmissions = maxQueuedCommands
	v = l.channelStatus()
	if v["form_contact"].(object)["state"] != "fresh" || v["dispatch_reason"] != "channel_queue_full" || v["can_dispatch"] != false || len(l.ready) != 0 {
		t.Fatal(v)
	}
}

func readinessFixture(t *testing.T, limited bool) *proxyMonitor {
	t.Helper()
	var allow map[string]channelInfo
	if limited {
		allow = map[string]channelInfo{"http": {Connection: "http"}}
	}
	m := testDVCMonitor(t, true, allow)
	l := newLane("http")
	l.lastSeen = time.Now()
	l.available.Store(true)
	m.lookup = func(name string) *lane {
		if name == l.name {
			return l
		}
		return nil
	}
	m.mainJournal = &journal{sample: make(chan struct{}, 1)}
	m.mainJournal.stats.Store(&object{"state": "warning", "sampled_at": time.Now().Unix() - 90, "keys": 87321, "key_limit": 100000, "page_size": 4096, "max_pages": 32768})
	m.rdpJournal = &journal{sample: make(chan struct{}, 1)}
	m.rdpJournal.stats.Store(&object{"state": "full", "reason": "completion_reserve", "sampled_at": time.Now().Unix(), "keys": 2, "key_limit": 100000,
		"reserved_bytes": 1234567, "reserved_limit_bytes": 67108864, "page_size": 4096, "max_pages": 32768, "internal": "private-data"})
	if !limited {
		s := m.visible()
		s["rdp"] = channelInfo{Connection: "rdp_dvc", dvc: &dvcRoute{ready: true, active: &dvcSession{}, seen: time.Now()}}
	}
	return m
}

func TestReadinessJournalIsolation(t *testing.T) {
	for _, limited := range []bool{true, false} {
		m := readinessFixture(t, limited)
		m.token, m.expires = "test", time.Now().Add(time.Minute)
		invoke := func(authorized bool) string {
			req := httptest.NewRequest("GET", "http://"+m.host+"/ui/channels", nil)
			if authorized {
				req.Header.Set("Authorization", "Bearer test")
			}
			rec := httptest.NewRecorder()
			m.ServeHTTP(rec, req)
			if authorized && rec.Code != 200 || !authorized && rec.Code != 401 {
				t.Fatalf("status %d", rec.Code)
			}
			return rec.Body.String()
		}
		if strings.Contains(invoke(false), "journals") {
			t.Fatal("anonymous counters")
		}
		body := invoke(true)
		if strings.Contains(body, "private-data") || !strings.Contains(body, "form_contact") {
			t.Fatal(body)
		}
		if limited {
			for _, key := range []string{"journals", "87321", "1234567", "completion_reserve", "journal_limit"} {
				if strings.Contains(body, key) {
					t.Fatal("aggregate in restricted view", key)
				}
			}
			continue
		}
		if !strings.Contains(body, `"journal_limit":"completion_reserve"`) || !strings.Contains(body, `"freshness":"stale"`) || !strings.Contains(body, "1234567") || len(m.mainJournal.sample) != 1 {
			t.Fatal(body)
		}
		m.rdpJournal.stats.Store(&object{"state": "unavailable", "sampled_at": time.Now().Unix(), "reason": "maintenance_failed"})
		if body = invoke(true); !strings.Contains(body, "maintenance_failed") || !strings.Contains(body, "87321") || strings.Contains(body, "journal_limit") {
			t.Fatal(body)
		}
	}
}

func monitorReceiptExample(t *testing.T, m *proxyMonitor) string {
	t.Helper()
	id, op := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC()
	short := shortResult(op, "succeeded", "result_storage_quota", "")
	e := committedReceipt(short, true)
	duration, execution := int64(13), int64(11)
	e.Channel, e.ID, e.At, e.Execution = "http", id, now.Add(47*time.Millisecond), &execution
	if committedReceipt(short, false).DeliveryStatus != "" {
		t.Fatal("unverified summary")
	}
	lookup, oldID := uuid.NewString(), uuid.NewString()
	earlier := now.Add(-time.Second)
	snapshot := object{"operation_id": oldID, "success": true, "status": "unknown", "error": "reconciled_unknown"}
	receiptFields(snapshot, "unknown", "", false)
	reviewed := projectOperation(snapshot)
	if reviewed.ExecutionOutcome != "unknown" || reviewed.DeliveryStatus != "reconciled" || reviewed.ResultReason != "reconciled_unknown" || reviewed.ResultAvailable == nil || *reviewed.ResultAvailable {
		t.Fatal(reviewed)
	}
	expiredID, waitingID, reusedID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	expired := projectOperation(object{"execution_outcome": "succeeded", "delivery_status": "stored", "result_available": true, "result_expires_at": float64(earlier.Unix())})
	waiting := projectOperation(object{"execution_outcome": "failed", "delivery_status": "stored", "result_available": true, "ack_pending": true})
	if err := m.history.write([]callEvent{
		{ID: reusedID, Channel: "http", Tool: "execute_query", Stage: "started", At: earlier},
		{ID: reusedID, Channel: "http", Stage: "reused", At: earlier},
		{ID: reusedID, Channel: "http", Stage: "returned", Outcome: "success", At: earlier},
		{ID: expiredID, Channel: "http", Tool: "get_operation", Stage: "started", At: earlier},
		{ID: expiredID, Channel: "http", Stage: "returned", Outcome: "success", Operation: uuid.NewString(), OperationState: "succeeded", At: earlier, operationView: expired},
		{ID: waitingID, Channel: "http", Tool: "get_operation", Stage: "started", At: earlier},
		{ID: waitingID, Channel: "http", Stage: "returned", Outcome: "success", Operation: uuid.NewString(), OperationState: "failed", At: earlier, operationView: waiting},
		{ID: lookup, Channel: "http", Tool: "get_operation", Stage: "started", At: earlier},
		{ID: lookup, Channel: "http", Stage: "returned", Outcome: "success", Operation: oldID, OperationState: "unknown", At: earlier, operationView: reviewed},
		{ID: id, Channel: "http", Tool: "execute_code_operation", Stage: "started", At: now},
		{ID: id, Channel: "http", Stage: "dispatched", At: now.Add(5 * time.Millisecond)},
		{ID: id, Channel: "http", Stage: "returned", Outcome: "success", Operation: op, OperationState: "queued", Duration: &duration, At: now.Add(13 * time.Millisecond), operationView: operationView{DeliveryStatus: "pending"}},
		e,
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestReadinessReceipt(t *testing.T) {
	m := readinessFixture(t, true)
	id := monitorReceiptExample(t, m)
	v := readMonitor(t, m.history, "call", url.Values{"id": {id}})["call"].(callRecord)
	if v.ExecutionOutcome != "succeeded" || v.OperationState != "succeeded" || v.DeliveryStatus != "summary_only" || v.ResultAvailable == nil || *v.ResultAvailable || v.ResultReason != "result_storage_quota" {
		t.Fatal(v)
	}
	bad := projectOperation(object{"execution_outcome": "private", "delivery_status": "private", "result_unavailable_reason": "private"})
	raw, _ := json.Marshal(bad)
	if strings.Contains(string(raw), "private") {
		t.Fatal("untrusted receipt fields")
	}
	for _, reason := range []string{"reconciling", "executor_restarted", "delivery_unknown", "consumer_changed"} {
		snapshot := object{"success": true, "status": "unknown", "error": reason}
		receiptFields(snapshot, "unknown", "", false)
		if got := projectOperation(snapshot); got.ResultReason != reason || got.ExecutionOutcome != "unknown" || got.DeliveryStatus != "pending" {
			t.Fatalf("lost operation reason %q: %+v", reason, got)
		}
	}
	view := projectOperation(object{"execution_outcome": "failed", "delivery_status": "stored", "result_available": true, "result_expires_at": float64(time.Now().Unix() - 1)})
	view.expire(time.Now())
	if view.DeliveryStatus != "expired" || view.ExecutionOutcome != "failed" || view.ResultAvailable == nil || *view.ResultAvailable {
		t.Fatal(view)
	}
}

// Identical history under both access policies. Restrict visibility only
// after recording the old calls, as when the allowlist changes on restart.
func readinessToolHistory(t *testing.T, m *proxyMonitor) {
	t.Helper()
	prior := m.history.extra.Load()
	all := maps.Clone(m.visible())
	all["files"] = channelInfo{Connection: "file"}
	m.history.extra.Store(&all)
	defer m.history.extra.Store(prior)
	now := time.Now().UTC().Add(-time.Minute)
	batch := make([]callEvent, 0, 1000)
	for i := 0; i < 500; i++ {
		id := uuid.NewString()
		at := now.Add(time.Duration(i) * time.Millisecond)
		batch = append(batch, callEvent{ID: id, Channel: "files", Tool: "get_metadata", Stage: "started", At: at},
			callEvent{ID: id, Channel: "files", Stage: "returned", Outcome: "success", At: at})
	}
	if err := m.history.write(batch); err != nil {
		t.Fatal(err)
	}
}

func TestReadinessBrowser(t *testing.T) {
	if os.Getenv("TOOLKIT_READINESS_BROWSER") != "1" {
		t.Skip("optional Chrome check")
	}
	var urls []string
	for i, limited := range []bool{false, true, false} {
		m := readinessFixture(t, limited)
		if i == 2 {
			m.rdpJournal.stats.Store(&object{"state": "unavailable", "sampled_at": time.Now().Unix(), "reason": "maintenance_failed"})
		}
		monitorReceiptExample(t, m)
		readinessToolHistory(t, m)
		srv := httptest.NewUnstartedServer(m)
		m.host = srv.Listener.Addr().String()
		srv.Start()
		t.Cleanup(srv.Close)
		urls = append(urls, srv.URL)
	}
	cmd := exec.CommandContext(t.Context(), "node", append([]string{"verify_readiness.cjs"}, urls...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
