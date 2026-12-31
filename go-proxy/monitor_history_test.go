package main

import (
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMonitorApprovalAfterMCPReturn(t *testing.T) {
	for _, early := range []bool{false, true} {
		r := callRecord{Times: map[string]time.Time{}}
		approval := callEvent{Stage: "approval", At: time.Now()}
		if early {
			r.apply(approval)
		}
		r.apply(callEvent{Stage: "returned", Operation: "op", OperationState: "running", Outcome: "success"})
		if !early {
			r.apply(approval)
		}
		if r.OperationState != "awaiting_approval" || r.MCP != "success" {
			t.Fatalf("early=%v: %+v", early, r)
		}
		if early {
			r.apply(callEvent{Stage: "running", At: time.Now()})
			if r.OperationState != "running" {
				t.Fatal(r.OperationState)
			}
		} else {
			r.apply(receiptEvent(object{"success": false, "rejection_reason": "user_declined"}))
			if r.OperationState != "rejected" || r.MCP != "success" || r.Reason != "user_declined" {
				t.Fatalf("%+v", r)
			}
		}
	}
}

func TestMonitorRestartAndLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	scope := map[string]channelInfo{"a": {Project: "old", Details: true}}
	limits := defaultLimits
	limits.count = 2
	h := openHistory(path, scope, limits)
	if h.db == nil {
		t.Fatal("no database")
	}
	now := time.Now()
	m := int64(7)
	detail := sampleCall("a", "success", now, &m)
	detail[1].Limit = &m
	lost := sampleCall("a", "active", now, nil)
	expired := sampleCall("a", "success", now.Add(-40*24*time.Hour), nil)
	h.flush(expired)
	if h.last("a") != nil {
		t.Fatal("old row not expired")
	}
	h.flush(append(detail, lost...))
	if h.gapTime() != nil {
		t.Fatal("unexpected gap")
	}
	h.close()

	h = openHistory(path, map[string]channelInfo{"a": {Project: "new"}}, limits)
	defer h.close()
	params := url.Values{"id": {detail[0].ID}}
	entry := readMonitor(t, h, "call", params)
	r := entry["call"].(callRecord)
	if entry["details"] != false || r.Limit != nil || r.Info.Project != "old" {
		t.Fatal(entry)
	}
	r = readMonitor(t, h, "call", url.Values{"id": {lost[0].ID}})["call"].(callRecord)
	if r.Outcome != "unknown" || r.Reason != "interrupted" {
		t.Fatal(r)
	}
	h.flush(sampleCall("a", "success", now.Add(time.Hour), nil))
	h.flush(sampleCall("a", "denied", now.Add(2*time.Hour), nil))
	if readMonitor(t, h, "log", nil)["count"] != 2 {
		t.Fatal("quota")
	}
	if _, code := h.read(t.Context(), "/ui/call", params); code != 404 {
		t.Fatal("expired card", code)
	}
	if _, err := h.db.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	h.flush(sampleCall("a", "error", now, nil))
	if h.gapTime() == nil || readMonitor(t, h, "log", nil)["count"] != 2 {
		t.Fatal("read-only storage failure")
	}
}
func TestMonitorQueueAndDisk(t *testing.T) {
	h := openHistory(t.TempDir(), map[string]channelInfo{"a": {}}, defaultLimits)
	defer h.close()
	if h.gapTime() == nil {
		t.Fatal("storage failure not reported")
	}
	if _, status := h.read(t.Context(), "/ui/log", nil); status != 503 {
		t.Fatal(status)
	}
	scope := map[string]channelInfo{"a": {}}
	limits := defaultLimits
	limits.queue = 1
	limits.pages = 48
	db := openHistory(filepath.Join(t.TempDir(), "size.sqlite3"), scope, limits)
	defer db.close()
	if db.db == nil {
		t.Fatal("no database")
	}
	var events []callEvent
	for i := 0; i < 200; i++ {
		events = append(events, sampleCall("a", "success", time.Now(), nil)...)
	}
	for i := 0; i < len(events); i += 8 {
		db.flush(events[i : i+8])
	}
	var pages int
	if err := db.db.QueryRow("PRAGMA page_count").Scan(&pages); err != nil || pages > limits.pages || readMonitor(t, db, "log", nil)["count"].(int) >= 200 {
		t.Fatal(err, pages)
	}
	tx, err := db.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	for _, e := range events {
		db.enqueue(e)
	}
	tx.Rollback()
	if time.Since(before) > time.Second || db.gapTime() == nil {
		t.Fatal("blocked on database or gap missing")
	}
}

func TestMonitorLateReceipt(t *testing.T) {
	for _, tool := range []string{"execute_query", "analyze_query"} {
		t.Run(tool, func(t *testing.T) { checkLateReceipt(t, tool) })
	}
}

func checkLateReceipt(t *testing.T, tool string) {
	t.Helper()
	root, l, j := localFixture(t)
	scope := map[string]channelInfo{l.name: {}}
	h := testHistory(t, scope)
	l.monitor = &proxyMonitor{history: h, channels: scope}
	old := l.directory
	lost := fileJob(tool)
	lost.args = object{"query": "ВЫБРАТЬ 7 КАК Число"}
	trace := &callTrace{id: uuid.NewString(), channel: l.name, h: h}
	lost.trace = trace
	trace.event(callEvent{Stage: "started", Tool: tool})
	wait := sendLocal(t, l, lost, true)
	markClaim(t, l, lost.id)
	err := l.reconcile(root, j)
	if tool == "analyze_query" {
		// A batch is never classified as a safe constant probe.
		if err != uncertain || !l.isBlocked() {
			t.Fatal("expected a blocked channel after losing a batch", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	expect(t, wait, "error", "delivery_unknown")
	ms := int64(800)
	trace.event(callEvent{Stage: "returned", Outcome: "unknown", Reason: "delivery_unknown", Duration: &ms})
	check := func(expected string) callRecord {
		t.Helper()
		for i := 0; i < 200; i++ {
			if result, code := h.read(t.Context(), "/ui/call", url.Values{"id": {trace.id}}); code == 200 {
				r := result["call"].(callRecord)
				if r.Outcome == expected && r.Duration != nil {
					return r
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("missing outcome", expected)
		return callRecord{}
	}
	unknown := check("unknown")
	dispatches := 0
	for _, stage := range unknown.Order {
		if stage == "dispatched" {
			dispatches++
		}
	}
	if dispatches != 1 || unknown.Job != lost.id {
		t.Fatal("expected exactly one dispatch of the original job", unknown.Order)
	}
	stats := readMonitor(t, h, "stats", nil)
	for i := 0; i < 2; i++ {
		respond(t, old, lost.id, true)
		l.nextAudit = time.Time{}
		l.history = ""
		if err := l.reconcile(root, j); err != nil {
			t.Fatal(err)
		}
	}
	r := check("success")
	if r.MCP != "unknown" || r.Receipt != "success" || *r.Duration != ms || r.Times["stopped"].IsZero() || r.Times["received"].IsZero() || r.Order[0] != "started" {
		t.Fatal(r)
	}
	if _, code := h.read(t.Context(), "/ui/log", url.Values{"version": {stats["version"].(string)}}); code != 409 {
		t.Fatal(code)
	}
	if readMonitor(t, h, "log", nil)["count"] != 1 {
		t.Fatal("duplicate")
	}
}

func BenchmarkMonitorStatus(b *testing.B) {
	for _, mode := range []string{"off", "on"} {
		b.Run(mode, func(b *testing.B) {
			l := newLane("a")
			l.fileChannel = true
			if mode == "on" {
				scope := map[string]channelInfo{"a": {}}
				h := openHistory(filepath.Join(b.TempDir(), "history.sqlite3"), scope, defaultLimits)
				l.monitor = &proxyMonitor{history: h, channels: scope}
				b.Cleanup(func() {
					h.close()
					if h.gapTime() != nil {
						b.Error("history incomplete")
					}
				})
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "bench", Version: "1"}, nil)
			ct, st := mcp.NewInMemoryTransports()
			srv, err := toolServer(l, nil, nil, nil).Connect(context.Background(), st, nil)
			if err != nil {
				b.Fatal(err)
			}
			defer srv.Close()
			session, err := client.Connect(b.Context(), ct, nil)
			if err != nil {
				b.Fatal(err)
			}
			defer session.Close()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				response, err := session.CallTool(b.Context(), &mcp.CallToolParams{Name: "get_channel_status", Arguments: json.RawMessage("{}")})
				if err != nil || response.IsError {
					b.Fatal(err)
				}
			}
			b.StopTimer()
		})
	}
}
