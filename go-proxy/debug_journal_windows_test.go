package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDebugJournalIdentity(t *testing.T) {
	m := testDVCMonitor(t, false, nil)
	h := &callHistory{db: m.history.db, scope: m.channels, events: make(chan callEvent, 10)}
	m.history = h
	q := new(debugQueue)
	s := debugSink{monitor: m, channel: "files", queue: q, delivery: "queued"}
	const secret = "SECRET-code-profile-variable-key"
	start := time.Now()
	if s.begin(uuid.NewString(), "debug_"+secret, "SSE", "", start) != nil {
		t.Fatal("unknown name")
	}
	a := s.begin(uuid.NewString(), "debug_get_call_stack", "SSE", secret, start)
	b := s.begin(uuid.NewString(), "debug_get_call_stack", "SSE", secret, start)
	if a.notice.ID == b.notice.ID {
		t.Fatal("coalesced calls")
	}
	out, why := debugOutcome(&mcp.CallToolResult{StructuredContent: object{"variables": secret, "duration_ms": 8888}}, nil)
	b.finish(start.Add(3*time.Millisecond), out, why)
	out, why = debugOutcome(&mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: secret}}}, nil)
	a.finish(start.Add(8*time.Millisecond), out, why)
	batch := q.batch("", 0, 10)
	if len(batch.Events) != 4 || batch.Events[2].MS != 3 || batch.Events[3].ID != a.notice.ID || batch.Events[3].MS != 8 || batch.Events[3].Reason != "tool_error" {
		t.Fatal(batch)
	}
	var events []callEvent
	for len(h.events) > 0 {
		events = append(events, <-h.events)
	}
	if len(events) != 4 {
		t.Fatal(events)
	}
	for range 2 {
		if err := h.write(events); err != nil {
			t.Fatal(err)
		}
	}
	rows := readMonitor(t, h, "log", nil)["calls"].([]callRecord)
	totals := readMonitor(t, h, "stats", nil)["totals"].(totals)
	if len(rows) != 2 || totals.Count != 2 || totals.Success != 1 || totals.Errors != 1 || totals.Milliseconds != 11 {
		t.Fatal(rows, totals)
	}
	for _, r := range rows {
		detail := readMonitor(t, h, "call", url.Values{"id": {r.ID}})["call"].(callRecord)
		if detail.Job != "" || detail.Start.UnixMilli() != start.UnixMilli() || len(detail.Order) != 2 || detail.ID == a.notice.ID && detail.Outcome != "error" {
			t.Fatal(detail)
		}
		raw, _ := json.Marshal([]any{detail, batch})
		if strings.Contains(string(raw), secret) {
			t.Fatal("sensitive data in journal")
		}
	}
}

func TestDebugJournalFailedWrite(t *testing.T) {
	m := testDVCMonitor(t, false, nil)
	h := &callHistory{db: m.history.db, scope: m.channels, events: make(chan callEvent, 2), limits: m.history.limits}
	m.history = h
	if _, err := h.db.Exec("CREATE TRIGGER fail_journal BEFORE INSERT ON calls BEGIN SELECT raise(ABORT, 'write error'); END"); err != nil {
		t.Fatal(err)
	}
	q := new(debugQueue)
	s := debugSink{monitor: m, channel: "files", queue: q, delivery: "queued"}
	c := s.begin(uuid.NewString(), "debug_continue", "SSE", "", time.Now())
	c.finish(time.Now(), "success", "")
	h.flush([]callEvent{<-h.events, <-h.events})
	var count int
	if err := h.db.QueryRow("SELECT count(*) FROM calls").Scan(&count); err != nil || count != 0 || h.gap.Load() == 0 {
		t.Fatal(err, count, h.gap.Load())
	}
	b := q.batch("", 0, 16)
	if len(b.Events) != 2 || b.Events[1].Outcome != "success" {
		t.Fatal(b)
	}
}

func TestDebugJournalLocal(t *testing.T) {
	_, d, _ := embeddedFixture(t)
	reg := testRegistry(t, t.TempDir(), nil)
	reg.cfg.debugPort = 12345
	reg.cfg.DebugLocalChannels = map[string]localJournalConfig{}
	d.registry = reg
	s := dbgsSession{client: d.client, debugger: uuid.NewString()}
	targets, err := s.targets(t.Context())
	if err != nil || len(targets) != 1 {
		t.Fatal(err)
	}
	target := targets[0]
	if d.matchLocalJournal(target).sink.delivery != "no_form" {
		t.Fatal("form required")
	}
	register := func(name, db, base string) *debugQueue {
		inst, attempt := uuid.NewString(), uuid.NewString()
		_, why := reg.bind(name, db, inst, attempt, false, time.Now())
		if why != "" {
			t.Fatal(why)
		}
		receipt := reg.receipt(name, inst, attempt)
		reg.cfg.DebugLocalChannels[name] = localJournalConfig{db, base}
		q := reg.registerJournal(name, inst, receipt, false)
		reg.localDebugForm(name, inst, receipt, "12345/7")
		return q
	}
	wrong := register("first", strings.Repeat("a", 64), uuid.NewString())
	if d.matchLocalJournal(target).sink.queue != nil {
		t.Fatal("matched by session number")
	}
	q := register("second", strings.Repeat("b", 64), target.BaseID)
	b := d.matchLocalJournal(target)
	if q == nil || b.sink.queue != q {
		t.Fatal("wrong binding")
	}
	host := httptest.NewServer(d.handler(t.Context()))
	defer host.Close()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "local", Version: "1"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: host.URL + "/debug/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for _, name := range []string{"debug_attach", "debug_detach"} {
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: object{}})
		if err != nil || res.IsError {
			t.Fatal(err, res)
		}
	}
	batch := q.batch("", 0, 10)
	if len(batch.Events) != 4 || batch.Events[0].Tool != "debug_attach" || batch.Events[3].Tool != "debug_detach" || batch.Events[3].Outcome != "success" || len(wrong.batch("", 0, 1).Events) != 0 {
		t.Fatal(batch)
	}
	register("third", strings.Repeat("c", 64), target.BaseID)
	if d.matchLocalJournal(target).sink.delivery != "ambiguous" {
		t.Fatal("ambiguous")
	}
	b.lease.leave()
	p := &pendingLocalCall{id: uuid.NewString(), name: "debug_continue", start: time.Now()}
	d.beginLocalCall(context.WithValue(t.Context(), localCallKey{}, p), b)
	if p.call.queue != nil {
		t.Fatal("rebound")
	}
}

func TestDebugJournalEmbedded(t *testing.T) {
	c, d, _ := embeddedFixture(t)
	m := testDVCMonitor(t, false, nil)
	m.history.localDebug.Store(true)
	d.monitor = m
	n := nativeNotice{ID: uuid.NewString(), Tool: "debug_status", Transport: "SSE", Start: time.Now().UnixMilli(), MS: 11, Outcome: "success"}
	send := func(method, proof string) *httptest.ResponseRecorder {
		data, _ := json.Marshal(n)
		req := httptest.NewRequest(method, "/internal/embedded-debug", bytes.NewReader(data))
		req.RemoteAddr = "127.0.0.1:9999"
		req.Header.Set("X-Toolkit-Debug-Binding", c.binding)
		req.Header.Set("X-Toolkit-Debug-Session", "7")
		req.Header.Set(debugJournalHeader, proof)
		out := httptest.NewRecorder()
		c.server.ServeHTTP(out, req)
		return out
	}
	proof := send("GET", "1").Header().Get(debugJournalHeader)
	if proof == "" || send("PUT", uuid.NewString()).Code != 403 {
		t.Fatal("grant")
	}
	for range 2 {
		if send("PUT", proof).Code != 204 {
			t.Fatal("finish")
		}
	}
	waitParityHandoff(t, "embedded", func() bool {
		calls := readMonitor(t, m.history, "log", nil)["calls"].([]callRecord)
		return len(calls) == 1 && calls[0].ID == n.ID && calls[0].Duration != nil && *calls[0].Duration == 11
	})
	if readMonitor(t, m.history, "stats", nil)["totals"].(totals).Count != 1 {
		t.Fatal("duplicate")
	}
	m.history.localDebug.Store(false)
	if _, code := m.history.read(t.Context(), "/ui/call", url.Values{"id": {n.ID}}); code != 404 || send("PUT", proof).Code != 403 {
		t.Fatal("hidden")
	}
}

func TestDebugJournalHistoryFilters(t *testing.T) {
	m := testDVCMonitor(t, false, nil)
	c := channelConnector{local: m}
	check := func(path string, want int) {
		t.Helper()
		out := httptest.NewRecorder()
		c.ServeHTTP(out, httptest.NewRequest("GET", "http://"+m.host+path, nil))
		if out.Code != want {
			t.Fatalf("%s: status %d, want %d", path, out.Code, want)
		}
	}
	for _, name := range []string{localDebugName, embeddedDebugName} {
		m.history.localDebug.Store(true)
		id := uuid.NewString()
		call := (debugSink{monitor: m, channel: name}).begin(id, "debug_get_call_stack", "Streamable HTTP", "", time.Now())
		call.finish(time.Now(), "success", "")
		filter := "?channel=" + url.QueryEscape(name)
		waitParityHandoff(t, name, func() bool {
			_, status := m.history.read(t.Context(), "/ui/call", url.Values{"id": {id}})
			return status == 200
		})
		for _, path := range []string{"/ui/log" + filter, "/ui/stats" + filter, "/ui/call" + filter + "&id=" + id} {
			check(path, 200)
			m.history.localDebug.Store(false)
			check(path, 404)
			m.history.localDebug.Store(true)
		}
		for _, path := range []string{"/ui/channels", "/mcp", "/1c/status", "/debug/mcp"} {
			check(path+filter, 400)
		}
		check("/ui/log"+filter+"&channel=files", 400)
	}
	check("/ui/log?channel=%40other", 400)
}

func TestDebugJournalOutcomes(t *testing.T) {
	for _, tc := range []struct {
		err             error
		outcome, reason string
	}{
		{nil, "unknown", "delivery_unknown"}, {context.DeadlineExceeded, "error", "timeout"}, {context.Canceled, "cancelled", "cancelled"},
		{errors.New("another MCP session owns the debugger"), "denied", "access_denied"},
		{errors.New("consumer_changed"), "unknown", "delivery_unknown"}, {errors.New("untrusted"), "error", "tool_error"},
	} {
		if out, why := debugOutcome(nil, tc.err); out != tc.outcome || why != tc.reason {
			t.Fatal(tc, out, why)
		}
	}
}

func TestDebugJournalReplay(t *testing.T) {
	q := new(debugQueue)
	s := debugSink{channel: "files", queue: q}
	now := time.Now()
	c := s.begin(uuid.NewString(), "debug_measure_list", "SSE", "", now)
	b := q.batch("", 0, 1)
	c.finish(now.Add(time.Second), "success", "")
	for _, ack := range []int64{0, 2} {
		if v := q.batch(b.Stream, ack, 1); len(v.Events) != 1 || v.Events[0] != b.Events[0] || v.Events[0].Monitor {
			t.Fatal(v)
		}
	}
	if v := q.batch("another", 1, 1); v.Events[0].Seq != 1 {
		t.Fatal(v)
	}
	if v := q.batch(b.Stream, 1, 1); v.Events[0].Seq != 2 || v.Events[0].Start != now.UnixMilli() {
		t.Fatal(v)
	}
	if v := q.batch(b.Stream, 2, 1); len(v.Events) != 0 {
		t.Fatal(v)
	}
	for range debugQueueLimit + 1 {
		q.push(c.notice)
	}
	if v := q.batch("", 0, debugQueueLimit); v.Dropped != 1 || len(v.Events) != debugQueueLimit {
		t.Fatal(v.Dropped)
	}
}

func TestDebugJournalFileAndDVC(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "presence"), 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	f := formSignal{Instance: uuid.NewString(), Session: uuid.NewString(), JournalAttempt: uuid.NewString()}
	l := newLane("files")
	l.fileChannel = true
	l.directory = filepath.Join(root, f.Session)
	l.presence = presenceSnapshot{f.Session, map[string]formObservation{f.Instance: {formSignal: f, seen: now}}}
	target, signal := l.fileJournalLocked(l.directory, now)
	a := l.debugSinkLocked().begin(uuid.NewString(), "debug_continue", "SSE", "", now)
	a.finish(now.Add(time.Second), "success", "")
	target.deliver(signal)
	file := filepath.Join(root, "presence", f.JournalAttempt+".debug.json")
	raw, err := os.ReadFile(file)
	if err != nil || strings.Count(string(raw), a.notice.ID) != 2 || strings.Contains(string(raw), "params") || len(l.slot) != 0 {
		t.Fatal(err, string(raw))
	}
	b := target.queue.batch("", 0, 2)
	signal.JournalAck, signal.JournalStream = 2, b.Stream
	target.deliver(signal)
	if _, err = os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("ack lost")
	}
	f.JournalAttempt = uuid.NewString()
	l.presence.forms[f.Instance] = formObservation{formSignal: f, seen: now}
	fresh, _ := l.fileJournalLocked(l.directory, now)
	if fresh.queue == target.queue {
		t.Fatal("reused attempt")
	}
	s := &dvcSession{gen: uuid.NewString(), journal: new(debugQueue)}
	s.journal.push(a.notice)
	b = s.journal.batch("", 0, 16)
	ack := func(gen string) bool {
		v, _ := json.Marshal(object{"generation": gen, "journal_stream": b.Stream, "journal_ack": 1})
		return s.ackJournal(v)
	}
	if ack(uuid.NewString()) || !ack(s.gen) || len(s.journal.batch("", 0, 1).Events) > 0 {
		t.Fatal("invalid generation or ack")
	}
}
