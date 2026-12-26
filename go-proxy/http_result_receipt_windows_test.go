package main

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Use the actual form handlers and a temporary journal. After a restart the
// first request may be the retried POST, without an intervening poll.
func receiptHandlers(r *channelRegistry) http.Handler {
	mux := http.NewServeMux()
	mountHTTPForms(mux, func(req *http.Request) *lane {
		r.router.Lock()
		defer r.router.Unlock()
		name := channel(req)
		if r.lanes[name] == nil {
			r.lanes[name] = newLane(name)
		}
		return r.lanes[name]
	}, r, r.j)
	return mux
}

func receiptDispatch(t *testing.T, r *channelRegistry, m dvcHello, version string, leased, journalled bool) (string, string) {
	t.Helper()
	if _, why := r.bind(m.Channel, m.DB, m.Instance, m.Attempt, false, time.Now()); why != "" {
		t.Fatal(why)
	}
	l := r.lanes[m.Channel]
	cmd := fileJob("execute_code")
	cmd.completed = make(chan struct{})
	if journalled {
		a := lookupArgs{RequestID: uuid.NewString(), Code: "Результат = 42;", ExecutionContext: "server"}
		id, created, err := r.j.reserve(l, a, "", nil)
		if err != nil || !created {
			t.Fatal("reserve", err)
		}
		cmd.id, cmd.journal = id, r.j
	}
	l.slot <- struct{}{}
	l.active = cmd
	req := httptest.NewRequest("GET", "/1c/poll?channel="+m.Channel+"&request_state_version=1", nil)
	req.Header.Set("X-Toolkit-Instance", m.Instance)
	req.Header.Set("X-Toolkit-Attempt", m.Attempt)
	req.Header.Set("X-Toolkit-Database", m.DB)
	if leased {
		req.Header.Set("X-Toolkit-Result-Lease", "1")
	}
	if version != "" {
		req.Header.Set("X-Toolkit-Result-Receipt", version)
	}
	rec := httptest.NewRecorder()
	receiptHandlers(r).ServeHTTP(rec, req)
	lease := rec.Header().Get("X-Toolkit-Lease")
	var body object
	if rec.Code != http.StatusOK || !canonical(lease) || json.Unmarshal(rec.Body.Bytes(), &body) != nil ||
		body["id"] != cmd.id || body["request_state_version"] != float64(1) || strings.Contains(rec.Body.String(), lease) {
		t.Fatal("invalid poll response", rec.Code)
	}
	v, marked := body["result_receipt_version"]
	if marked != (version == "1" && leased && journalled) || marked && v != float64(1) ||
		body["params"].(object)["result_receipt_version"] != nil {
		t.Fatal("incorrect receipt negotiation")
	}
	if !leased {
		lease = ""
	}
	return cmd.id, lease
}

func receiptPost(t *testing.T, handler http.Handler, channel, lease, raw string, want int) {
	t.Helper()
	req := httptest.NewRequest("POST", "/1c/result?channel="+channel, strings.NewReader(raw))
	if lease != "" {
		req.Header.Set("X-Toolkit-Lease", lease)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != want || lease != "" && strings.Contains(rec.Body.String(), lease) {
		t.Fatalf("result status %d, want %d", rec.Code, want)
	}
	if want == 200 && strings.TrimSpace(rec.Body.String()) != `{"status":"ok","success":true}` {
		t.Fatal("unexpected receipt")
	}
}

func TestHTTPReceiptNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name, version      string
		leased, journalled bool
	}{
		{"old", "", true, true}, {"unsupported", "2", true, true},
		{"no_lease", "1", false, true}, {"no_journal", "1", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRegistry(t, t.TempDir(), nil)
			m := testHello()
			id, lease := receiptDispatch(t, r, m, tc.version, tc.leased, tc.journalled)
			raw := `{"id":"` + id + `","success":true}`
			h := receiptHandlers(r)
			receiptPost(t, h, m.Channel, lease, raw, 200)
			receiptPost(t, h, m.Channel, lease, raw, 409)
			dispatchCount(t, r.j, "SELECT count(*) FROM http_result_ack", 0)
		})
	}
}

func TestHTTPReceiptLostAck(t *testing.T) {
	for _, mode := range []string{"stored", "summary_only", "restart_before_commit"} {
		t.Run(mode, func(t *testing.T) {
			root, m := t.TempDir(), testHello()
			var id, lease, raw string
			var times [3]float64
			readTimes := func(t *testing.T, j *journal) [3]float64 {
				t.Helper()
				var v [3]float64
				if err := j.db.QueryRow(`SELECT o.updated,coalesce(o.expires,0),a.expires
 FROM operations o JOIN http_result_ack a ON o.id=a.operation WHERE o.id=?`, id).Scan(&v[0], &v[1], &v[2]); err != nil {
					t.Fatal(err)
				}
				return v
			}
			commit := func(t *testing.T, r *channelRegistry) {
				h := receiptHandlers(r)
				receiptPost(t, h, m.Channel, uuid.NewString(), raw, 409)
				receiptPost(t, h, m.Channel, lease, raw, 200)
				times = readTimes(t, r.j)
				receiptPost(t, h, m.Channel, lease, raw, 200)
				d := sha256.Sum256([]byte(raw))
				var stored bool
				if err := r.j.db.QueryRow("SELECT length(proof)=64 AND proof<>? AND body_digest=? FROM http_result_ack WHERE operation=?", lease, d[:], id).Scan(&stored); err != nil || !stored {
					t.Fatal("wrong proof or wire digest", err)
				}
				dispatchCount(t, r.j, "SELECT count(*) FROM http_delivery", 0)
				if mode == "summary_only" {
					dispatchCount(t, r.j, "SELECT count(*) FROM operations WHERE result IS NULL AND execution_outcome='succeeded' AND error_code='result_storage_quota'", 1)
				}
			}
			t.Run("issue", func(t *testing.T) {
				r := testRegistry(t, root, nil)
				id, lease = receiptDispatch(t, r, m, "1", true, true)
				text := "<xml>&"
				if mode == "summary_only" {
					text += strings.Repeat("a", resultLimit)
				}
				raw = `{"id":"` + id + `", "data":"` + text + `","success":true}` + "\n"
				if mode != "restart_before_commit" {
					commit(t, r)
				}
			})
			if mode == "restart_before_commit" {
				t.Run("late_result", func(t *testing.T) { commit(t, testRegistry(t, root, nil)) })
			}
			t.Run("replay_after_restart", func(t *testing.T) {
				r := testRegistry(t, root, nil)
				h := receiptHandlers(r)
				receiptPost(t, h, m.Channel, lease, raw, 200)
				receiptPost(t, h, m.Channel, "", raw, 409)
				receiptPost(t, h, m.Channel, uuid.NewString(), raw, 409)
				receiptPost(t, h, "other", lease, raw, 409)
				receiptPost(t, h, m.Channel, lease, strings.TrimSpace(raw), 409)
				receiptPost(t, h, m.Channel, lease, strings.Replace(raw, "xml", "XML", 1), 409)
				receiptPost(t, h, m.Channel, lease, strings.Replace(raw, id, uuid.NewString(), 1), 409)
				receiptPost(t, h, m.Channel, lease, raw, 200)
				if readTimes(t, r.j) != times {
					t.Fatal("replay changed timestamps")
				}
				dispatchCount(t, r.j, "SELECT count(*) FROM operations", 1)
				dispatchCount(t, r.j, "SELECT count(*) FROM http_delivery", 0)
				if _, err := r.j.db.Exec("UPDATE http_result_ack SET expires=1"); err != nil {
					t.Fatal(err)
				}
				receiptPost(t, h, m.Channel, lease, raw, 409)
			})
		})
	}
}

func TestHTTPReceiptRollbackAndContext(t *testing.T) {
	r, m := testRegistry(t, t.TempDir(), nil), testHello()
	m.DB = "v2:own:" + m.DB + ":" + strings.Repeat("b", 64)
	id, lease := receiptDispatch(t, r, m, "1", true, true)
	raw := `{"id":"` + id + `","success":false,"error":"test"}`
	h := receiptHandlers(r)
	exec := func(query string) {
		t.Helper()
		if _, err := r.j.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TRIGGER deny_receipt BEFORE UPDATE OF result ON operations BEGIN SELECT RAISE(ABORT,'fixture'); END")
	receiptPost(t, h, m.Channel, lease, raw, 409)
	dispatchCount(t, r.j, "SELECT count(*) FROM http_delivery", 1)
	dispatchCount(t, r.j, "SELECT count(*) FROM http_result_ack WHERE body_digest IS NOT NULL", 0)
	exec("DROP TRIGGER deny_receipt")
	receiptPost(t, h, m.Channel, lease, raw, 200)
	receiptPost(t, h, m.Channel, lease, raw, 200)
	exec("UPDATE database_home SET generation=generation+1")
	receiptPost(t, h, m.Channel, lease, raw, 409)
	exec("UPDATE database_home SET generation=generation-1")
	receiptPost(t, h, m.Channel, lease, raw, 200)
	exec("UPDATE channel_binding SET file=1; UPDATE channel_binding SET file=0")
	receiptPost(t, h, m.Channel, lease, raw, 409)
}

func TestHTTPReceiptConcurrent(t *testing.T) {
	r, m := testRegistry(t, t.TempDir(), nil), testHello()
	id, lease := receiptDispatch(t, r, m, "1", true, true)
	raw := `{"id":"` + id + `","success":true}`
	old := r.lanes[m.Channel].active
	h := receiptHandlers(r)
	start, results := make(chan struct{}), make(chan int, 8)
	for range cap(results) {
		go func() {
			req := httptest.NewRequest("POST", "/1c/result?channel="+m.Channel, strings.NewReader(raw))
			req.Header.Set("X-Toolkit-Lease", lease)
			rec := httptest.NewRecorder()
			<-start
			h.ServeHTTP(rec, req)
			results <- rec.Code
		}()
	}
	close(start)
	for range cap(results) {
		select {
		case status := <-results:
			if status != 200 {
				t.Fatal(status)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("concurrent result blocked")
		}
	}
	if len(old.done) != 1 || r.lanes[m.Channel].active != nil {
		t.Fatal("submitted more than one result")
	}
	next, nextLease := receiptDispatch(t, r, m, "1", true, true)
	receiptPost(t, h, m.Channel, lease, raw, 200)
	if r.lanes[m.Channel].pendingHTTP != next || r.lanes[m.Channel].active.id != next {
		t.Fatal("replayed result changed current command")
	}
	receiptPost(t, h, m.Channel, nextLease, strings.Replace(raw, id, next, 1), 200)
	dispatchCount(t, r.j, "SELECT count(*) FROM operations WHERE state='succeeded'", 2)
}

func TestHTTPReceiptExpiryAndReconnect(t *testing.T) {
	r, m := testRegistry(t, t.TempDir(), nil), testHello()
	id, lease := receiptDispatch(t, r, m, "1", true, true)
	raw := `{"id":"` + id + `","success":true}`
	h := receiptHandlers(r)
	receiptPost(t, h, m.Channel, lease, raw, 200)
	r.leave(m.Channel, m.Instance, m.Attempt, lease, false)
	m.Attempt = uuid.NewString()
	if _, why := r.bind(m.Channel, m.DB, m.Instance, m.Attempt, false, time.Now()); why != "" {
		t.Fatal(why)
	}
	next := r.receipt(m.Channel, m.Instance, m.Attempt)
	if next == "" || next == lease {
		t.Fatal("new form attempt did not get a new lease")
	}
	receiptPost(t, h, m.Channel, next, raw, 409)
	receiptPost(t, h, m.Channel, lease, raw, 200)
	if _, err := r.j.db.Exec("UPDATE operations SET expires=1"); err != nil {
		t.Fatal(err)
	}
	receiptPost(t, h, m.Channel, lease, raw, 409)
	if _, err := r.j.db.Exec("UPDATE http_result_ack SET expires=1"); err != nil {
		t.Fatal(err)
	}
	l := r.lanes[m.Channel]
	unsent, created, err := r.j.reserve(l, lookupArgs{RequestID: uuid.NewString(), Code: "Результат = 42;", ExecutionContext: "server"}, "", nil)
	if err != nil || !created || r.j.dispatchHTTPResult(m.Channel, unsent, next, true) != nil {
		t.Fatal("dispatch failed", err)
	}
	dispatchCount(t, r.j, "SELECT count(*) FROM http_result_ack", 1)
	if err := r.j.expireUnsentHTTP(m.Channel, unsent, next); err != nil {
		t.Fatal(err)
	}
	dispatchCount(t, r.j, "SELECT count(*) FROM http_result_ack", 0)
	receiptPost(t, h, m.Channel, next, strings.Replace(raw, id, unsent, 1), 409)
}

func TestHTTPReceiptMonitorRecovery(t *testing.T) {
	for _, visibility := range []string{"automatic", "restricted"} {
		t.Run(visibility, func(t *testing.T) {
			root, m := t.TempDir(), testHello()
			path := filepath.Join(root, "calls.sqlite3")
			scope := map[string]channelInfo{m.Channel: {Connection: "http"}, "other": {Connection: "http"}}
			var id, lease string
			t.Run("dispatch", func(t *testing.T) {
				r := testRegistry(t, root, nil)
				id, lease = receiptDispatch(t, r, m, "1", true, true)
			})
			// Retain the original call plus lookups and unrelated calls sharing
			// the operation ID. Only one record has the full HTTP job key.
			h := openHistory(path, scope, defaultLimits)
			seed := func(channel, tool, job, session string) string {
				call := uuid.NewString()
				now := time.Now().Add(-time.Second)
				h.flush([]callEvent{
					{ID: call, Channel: channel, Tool: tool, Stage: "started", At: now},
					{ID: call, Channel: channel, Job: job, Session: session, Stage: "queued", At: now},
					{ID: call, Channel: channel, Operation: id, OperationState: "running", Stage: "returned", Outcome: "success", At: now},
				})
				return call
			}
			original := seed(m.Channel, "execute_code_operation", id, "")
			unchanged := []string{
				seed(m.Channel, "get_operation", "", ""),
				seed(m.Channel, "get_operation_by_request_id", "", ""),
				seed(m.Channel, "execute_code_operation", id, uuid.NewString()),
				seed("other", "execute_code_operation", id, ""),
			}
			h.close()
			var allow map[string]channelInfo
			if visibility == "restricted" {
				allow = map[string]channelInfo{"other": {Connection: "http"}}
				unchanged = append(unchanged, original)
			}
			r := testRegistry(t, root, allow)
			if _, ok := r.monitor.visible()[m.Channel]; ok != (visibility == "automatic") {
				t.Fatal("incorrect visibility after restart")
			}
			r.monitor.channels = r.monitor.visible()
			r.monitor.history = openHistory(path, r.monitor.channels, defaultLimits)
			post := receiptHandlers(r)
			raw := `{"id":"` + id + `","success":true,"execution_ms":13,"data":"secret"}`
			receiptPost(t, post, m.Channel, lease, raw, 200)
			receiptPost(t, post, m.Channel, lease, raw, 200)
			r.monitor.history.close()
			h = openHistory(path, scope, defaultLimits)
			defer h.close()
			record := func(call string) callRecord {
				return readMonitor(t, h, "call", url.Values{"id": {call}})["call"].(callRecord)
			}
			if visibility == "automatic" {
				row := record(original)
				if row.Operation != id || row.Receipt != "success" || row.DeliveryStatus != "stored" || row.OperationState != "succeeded" || row.Execution == nil || *row.Execution != 13 {
					t.Fatal("missing final receipt")
				}
			}
			for _, call := range unchanged {
				if row := record(call); row.Receipt != "" || row.OperationState != "running" {
					t.Fatal("receipt crossed history scope")
				}
			}
		})
	}
}
