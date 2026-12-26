package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func admissionJournal(t *testing.T) *journal {
	t.Helper()
	j, err := openJournal(filepath.Join(t.TempDir(), "operations.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.close)
	return j
}

func submitForAdmission(t *testing.T, j *journal, l *lane, key string) object {
	t.Helper()
	out, err := j.submit(t.Context(), l, lookupArgs{RequestID: key, Code: "Результат = 1;", ExecutionContext: "server"})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAdmissionLegacyClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := admissionJournal(t)
		l := newLane("legacy")
		l.legacy()
		time.Sleep(5 * time.Minute)
		if out := submitForAdmission(t, j, l, "stale"); out["error"] != "consumer_unavailable" {
			t.Fatal(out)
		}
		dispatchCount(t, j, "SELECT count(*) FROM operations", 0)
		l.legacy()
		snap := submitForAdmission(t, j, l, "expired")
		id := snap["operation_id"].(string)
		synctest.Wait()
		time.Sleep(startBudget)
		synctest.Wait()
		l.legacy()
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // poll once, without long polling
		if wire, ok := l.poll(ctx, ""); ok {
			t.Fatal("late execution", wire)
		}
		if out := submitForAdmission(t, j, l, "expired"); out["operation_id"] != id || out["status"] != "failed" || out["error"] != startExpired {
			t.Fatal(out)
		}
		dispatchCount(t, j, "SELECT count(*) FROM operations WHERE reserve_bytes>0", 0)
	})
}

func TestAdmissionClientWaitAndLateReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := admissionJournal(t)
		l := newLane("legacy")
		l.legacy()
		ctx, cancel := context.WithCancel(t.Context())
		snap, err := j.submit(ctx, l, lookupArgs{RequestID: "late", Code: "Результат = 1;", ExecutionContext: "server", WaitTimeoutMS: 1})
		cancel()
		if err != nil || snap["status"] != "queued" {
			t.Fatal(snap, err)
		}
		id := snap["operation_id"].(string)
		for range 3 {
			time.Sleep(50 * time.Second)
			l.legacy()
		}
		time.Sleep(30*time.Second - 2*time.Millisecond)
		l.legacy()
		wire, ok := l.poll(t.Context(), "")
		if !ok || wire["id"] != id || l.remaining(id) != 1 {
			t.Fatal(wire, l.remaining(id))
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		l.legacy()
		if out := submitForAdmission(t, j, l, "late"); out["operation_id"] != id || out["status"] != "running" {
			t.Fatal(out)
		}
		if !l.finish(object{"id": id, "success": true, "data": 1}, "") {
			t.Fatal("late receipt")
		}
		if out := submitForAdmission(t, j, l, "late"); out["status"] != "succeeded" || out["operation_id"] != id {
			t.Fatal(out)
		}
		dispatchCount(t, j, "SELECT count(*) FROM operations", 1)
	})
}

func TestAdmissionQueueIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := admissionJournal(t)
		a, b := newLane("a"), newLane("b")
		a.legacy()
		b.legacy()
		active := submitForAdmission(t, j, a, "active")
		if wire, ok := a.poll(t.Context(), ""); !ok || wire["id"] != active["operation_id"] {
			t.Fatal(wire)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for i := range maxQueuedCommands {
			cmd := testRead(fmt.Sprintf("ВЫБРАТЬ %d", i))
			if reason := a.admit(cmd); reason != "" {
				t.Fatal(i, reason)
			}
			go a.send(ctx, cmd)
		}
		synctest.Wait()
		if out := a.channelStatus(); out["queued_count"] != maxQueuedCommands || out["awaiting_result_count"] != 1 {
			t.Fatal(out)
		}
		if out := submitForAdmission(t, j, a, "excess"); out["error"] != queueFull {
			t.Fatal(out)
		}
		if out := submitForAdmission(t, j, a, "active"); out["operation_id"] != active["operation_id"] || out["status"] != "running" {
			t.Fatal(out)
		}
		bID := submitForAdmission(t, j, b, "active")["operation_id"]
		if wire, ok := b.poll(t.Context(), ""); !ok || wire["id"] != bID || !b.finish(object{"id": bID, "success": true}, "") {
			t.Fatal("other channel blocked", wire)
		}
		dispatchCount(t, j, "SELECT count(*) FROM operations", 2)
		cancel()
		synctest.Wait()
		if !a.finish(object{"id": active["operation_id"], "success": true}, "") {
			t.Fatal("cannot finish")
		}
		synctest.Wait()
		if a.status()["queued_count"] != 0 {
			t.Fatal("admission leaked")
		}
	})
}

func TestAdmissionNewAttempt(t *testing.T) {
	r := testRegistry(t, t.TempDir(), nil)
	instance := uuid.NewString()
	bind := func() string {
		attempt := uuid.NewString()
		if _, reason := r.bind("a", strings.Repeat("b", 64), instance, attempt, false, time.Now()); reason != "" {
			t.Fatal(reason)
		}
		return r.receipt("a", instance, attempt)
	}
	bind()
	l := r.lanes["a"]
	cmd := testRead("ВЫБРАТЬ 42")
	if why := l.admit(cmd); why != "" {
		t.Fatal(why)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan object, 1)
	go func() { reply, _ := l.send(ctx, cmd); done <- reply }()
	select {
	case <-l.ready:
	case <-ctx.Done():
		t.Fatal("not waiting for poll")
	}
	receipt := bind()
	if wire, ok := l.pollForm(ctx, "", l.epoch, instance, receipt, true); ok {
		t.Fatal("issued to a new attempt", wire)
	}
	expect(t, done, "error", "consumer_changed")
}

func TestAdmissionFileDeadline(t *testing.T) {
	l, j := dispatchFixture(t, t.TempDir())
	cmd := fileJob("execute_code")
	id, _, err := j.reserve(l, lookupArgs{Code: "test", RequestID: "once"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd.id, cmd.journal = id, j
	if err = l.dispatch(t.Context(), cmd, func(context.Context, string, string) error { return context.DeadlineExceeded }); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	if out, err := j.snapshot(l.name, id); err != nil || out["status"] != "failed" || out["error"] != startExpired {
		t.Fatal(out, err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='cancelled' AND cleaned=1", 1)
}

func TestAdmissionDVCBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &dvcSession{gen: "gen", route: &dvcRoute{}}
		s.route.active = s
		c := &dvcCall{key: dvcKey{Origin: s.gen}, deadline: time.Now().Add(startBudget), command: []byte(`{"job":{}}`)}
		time.Sleep(2 * time.Second)
		wire, why := s.prepareDispatch(c)
		var result object
		if why != "" || json.Unmarshal(wire, &result) != nil || result["start_ms"] != float64(178000) {
			t.Fatal(why, string(wire))
		}
		time.Sleep(startBudget - 2*time.Second)
		if _, why := s.prepareDispatch(c); why != startExpired {
			t.Fatal(why)
		}
	})
}

func TestAdmissionUnsentReservations(t *testing.T) {
	t.Run("HTTP", func(t *testing.T) {
		j := admissionJournal(t)
		l := newLane("http")
		l.legacy()
		args := lookupArgs{RequestID: "late", Code: "Результат = 1;", ExecutionContext: "server"}
		id, _, err := j.reserve(l, args, "", nil)
		if err != nil || j.dispatchHTTP(l.name, id, "lease") != nil {
			t.Fatal("cannot reserve", err)
		}
		if j.expireUnsentHTTP(l.name, id, "different") == nil {
			t.Fatal("cancelled a different poll")
		}
		if err = j.expireUnsentHTTP(l.name, id, "lease"); err != nil {
			t.Fatal(err)
		}
		dispatchCount(t, j, "SELECT count(*) FROM http_delivery", 0)
		if out := submitForAdmission(t, j, l, args.RequestID); out["operation_id"] != id || out["error"] != startExpired {
			t.Fatal(out)
		}
	})
	t.Run("DVC", func(t *testing.T) {
		h := testDVCHub(t)
		r := &dvcRoute{h: h, binding: uuid.NewString(), name: "demo"}
		s := &dvcSession{route: r, gen: uuid.NewString(), w: &dvcWire{lim: dvcMax}}
		r.active = s
		c := &dvcCall{key: dvcKey{uuid.NewString(), uuid.NewString(), s.gen, strings.Repeat("a", 64)}, request: "key", tool: "execute_query"}
		if why := s.reserve(c); why != "" {
			t.Fatal(why)
		}
		if err := s.cancelUnsent(c, startExpired); err != nil {
			t.Fatal(err)
		}
		dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NULL", 0)
		if out := r.invoke(t.Context(), "get_operation_by_request_id", object{"request_id": c.request}); out["operation_id"] != c.key.Operation || out["error"] != startExpired {
			t.Fatal(out)
		}
	})
}

func TestAdmissionMCPSessionChannel(t *testing.T) {
	idx, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, sse := range []bool{false, true} {
		t.Run(fmt.Sprint("sse=", sse), func(t *testing.T) {
			h := channelMCPHandler(func(r *http.Request) *mcp.Server {
				return toolServer(newLane(channel(r)), nil, idx, nil)
			})
			server := httptest.NewServer(h)
			defer server.Close()
			client := &http.Client{Timeout: 5 * time.Second}
			id, endpoint := "", "/mcp?channel=alpha"
			if sse {
				req, _ := http.NewRequest(http.MethodGet, server.URL+endpoint, nil)
				req.Header.Set("Accept", "text/event-stream")
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				lines := bufio.NewScanner(res.Body)
				for lines.Scan() {
					if data, ok := strings.CutPrefix(lines.Text(), "data:"); ok {
						endpoint = strings.TrimSpace(data)
						break
					}
				}
				if !strings.Contains(endpoint, "sessionid=") || strings.Contains(endpoint, "channel=") {
					t.Fatal(endpoint)
				}
			}
			post := func(target, body string, code int) string {
				req, _ := http.NewRequest(http.MethodPost, server.URL+target, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				if id != "" {
					req.Header.Set("Mcp-Session-Id", id)
				}
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				data, _ := io.ReadAll(res.Body)
				if res.StatusCode != code {
					t.Fatalf("%d want %d: %s", res.StatusCode, code, data)
				}
				return res.Header.Get("Mcp-Session-Id")
			}
			want := 200
			if sse {
				want = 202
			}
			id = post(endpoint, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"test","version":"1"},"capabilities":{}}}`, want)
			if !sse && id == "" {
				t.Fatal("missing session")
			}
			wrong := "/mcp?channel=beta"
			if sse {
				wrong = endpoint + "&channel=beta"
			}
			post(wrong, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, 404)
			post(endpoint, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, 202)
		})
	}
}
