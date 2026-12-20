package main

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testRegistry(t *testing.T, root string, allow map[string]channelInfo) *channelRegistry {
	t.Helper()
	cfg := settings{AutoRegister: true, exchange: filepath.Join(root, "exchange"), httpChannel: "100"}
	cfg.Monitor.Channels = allow
	scope, err := monitorChannels(cfg)
	if err != nil {
		t.Fatal(err)
	}
	j, err := openJournal(filepath.Join(root, "operations.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.close)
	m := &proxyMonitor{channels: scope, history: &callHistory{scope: scope}}
	r, err := openRegistry(context.Background(), cfg, j, m, &sync.Mutex{}, map[string]*lane{}, map[string]*mcp.Server{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.close)
	return r
}

func TestRegisterHTTP(t *testing.T) {
	r := testRegistry(t, t.TempDir(), nil)
	l := newLane("101")
	r.lanes[l.name] = l
	id, attempt, db := uuid.NewString(), uuid.NewString(), strings.Repeat("a", 64)
	req := httptest.NewRequest("GET", "/1c/poll?channel=101", nil)
	req.Header.Set("X-Toolkit-Instance", id)
	req.Header.Set("X-Toolkit-Attempt", attempt)
	rec := httptest.NewRecorder()
	if r.poll(rec, req, l) || rec.Code != 204 || rec.Header().Get("X-Toolkit-Registration") != "1" {
		t.Fatal("discovery")
	}
	req.Header.Set("X-Toolkit-Database", "not a database")
	if r.poll(httptest.NewRecorder(), req, l) || len(r.monitor.visible()) != 1 {
		t.Fatal("invalid registration created a channel")
	}
	req.Header.Set("X-Toolkit-Database", db)
	for i := 0; i < 2; i++ {
		if !r.poll(httptest.NewRecorder(), req, l) {
			t.Fatal("valid poll rejected")
		}
	}
	if len(l.registration.forms) != 1 || len(r.monitor.visible()) != 2 || l.legacy() {
		t.Fatal("duplicate or unprotected route")
	}
	now := time.Now()
	for _, bad := range []string{"../bad", "NUL", " ", "bad/dir", strings.Repeat("a", 65)} {
		if _, reason := r.bind(bad, db, id, attempt, true, now); reason != "invalid_registration" {
			t.Fatal(bad, reason)
		}
	}
	if _, reason := r.bind("101", db, id, attempt, true, now); reason != "channel_conflict" {
		t.Fatal(reason)
	}
	if _, reason := r.bind("101", strings.Repeat("b", 64), id, attempt, false, now); reason != "channel_conflict" {
		t.Fatal(reason)
	}
	if _, reason := r.bind("101", db, id, uuid.NewString(), false, now); reason != "" {
		t.Fatal(reason)
	}
	r.disconnect(httptest.NewRecorder(), req)
	if !l.registration.available(now) {
		t.Fatal("old disconnect removed a newer connection")
	}
	if _, reason := r.bind("101", db, uuid.NewString(), uuid.NewString(), false, now); reason != "" {
		t.Fatal(reason)
	}
	row := object{}
	if !l.describeRegistration(row, now) || row["signal"] != "duplicate" || row["session_count"] != 2 || row["database_id"] != db {
		t.Fatal(row)
	}
	if l.describeRegistration(row, now.Add(registrationTTL)) {
		t.Fatal("inactive dynamic channel")
	}
	b, reason := r.bind("100", db, id, attempt, false, now)
	if reason != "" || b.dynamic {
		t.Fatal("permanent channel", b, reason)
	}
	req.URL.RawQuery = "channel=100"
	r.disconnect(httptest.NewRecorder(), req)
	if !r.lanes["100"].describeRegistration(row, now) || row["session_count"] != 0 || row["signal"] != "stale" {
		t.Fatal(row)
	}
}

func TestRegistrationFileRestart(t *testing.T) {
	root := t.TempDir()
	db := strings.Repeat("1", 64)
	id := uuid.NewString()
	t.Run("join", func(t *testing.T) {
		r := testRegistry(t, root, map[string]channelInfo{})
		old := newLane("Alpha")
		r.lanes[old.name] = old
		probe, err := readObject(filepath.Join(r.folder, "probe.json"), 4096)
		if err != nil {
			t.Fatal(err)
		}
		submit := func(challenge string) object {
			a := uuid.NewString()
			body := object{"attempt": a, "version": 1, "channel": "Alpha", "instance": id, "database_id": db, "probe": challenge}
			if err := publish(filepath.Join(r.folder, a+".join.json"), body); err != nil {
				t.Fatal(err)
			}
			for end := time.Now().Add(6 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
				if response, err := readObject(filepath.Join(r.folder, a+".reply.json"), 4096); err == nil {
					return response
				}
			}
			t.Fatal("registration reply timeout")
			return nil
		}
		if reply := submit(uuid.NewString()); reply["error"] != "stale_probe" {
			t.Fatal(reply)
		}
		if reply := submit(probe["id"].(string)); reply["success"] != true || reply["dynamic"] != true {
			t.Fatal(reply)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.monitor.visible()) != 0 || !r.lanes["Alpha"].fileChannel || !old.retired {
			t.Fatal("allowlist or stale route")
		}
		if _, reason := old.permission("execute_query", nil); reason == "" {
			t.Fatal("old HTTP handler still allowed")
		}
		if _, err := os.Stat(filepath.Join(r.cfg.exchange, "Alpha")); !os.IsNotExist(err) {
			t.Fatal("legacy directory published")
		}
	})
	r := testRegistry(t, root, nil)
	if _, reason := r.bind("alpha", db, id, uuid.NewString(), true, time.Now()); reason != "channel_conflict" {
		t.Fatal(reason)
	}
	if _, reason := r.bind("Alpha", strings.Repeat("2", 64), id, uuid.NewString(), true, time.Now()); reason != "channel_conflict" {
		t.Fatal(reason)
	}
	if _, reason := r.bind("Alpha", db, id, uuid.NewString(), true, time.Now()); reason != "" {
		t.Fatal(reason)
	}
	if r.monitor.visible()["Alpha"].Connection != "file" {
		t.Fatal("file channel missing")
	}
}

func TestRegistrationSwitch(t *testing.T) {
	r := testRegistry(t, t.TempDir(), nil)
	db, instance, first := strings.Repeat("a", 64), uuid.NewString(), uuid.NewString()
	bind := func(channel, form, attempt string) *lane {
		t.Helper()
		if _, reason := r.bind(channel, db, form, attempt, false, time.Now()); reason != "" {
			t.Fatal(reason)
		}
		return r.lanes[channel]
	}
	old := bind("100", instance, first)
	bind("100", uuid.NewString(), uuid.NewString())
	job100 := &job{id: uuid.NewString(), tool: "execute_query", done: make(chan object, 1), completed: make(chan struct{}), dispatched: true}
	old.slot <- struct{}{}
	old.active = job100
	req := httptest.NewRequest("POST", "/1c/disconnect?channel=100", nil)
	req.Header.Set("X-Toolkit-Instance", instance)
	req.Header.Set("X-Toolkit-Attempt", first)
	r.disconnect(httptest.NewRecorder(), req)
	if len(old.registration.forms) != 1 {
		t.Fatal("other form disconnected")
	}
	next := bind("101", instance, uuid.NewString())
	body := object{"id": job100.id, "success": true, "data": "100"}
	if next.finish(body, "") || !old.finish(body, "") {
		t.Fatal("late answer misrouted")
	}
	if (<-job100.done)["data"] != "100" || next.active != nil {
		t.Fatal("channels not isolated")
	}
	if bind("100", instance, uuid.NewString()) != old {
		t.Fatal("permanent lane replaced")
	}
	r.disconnect(httptest.NewRecorder(), req)
	if len(old.registration.forms) != 2 {
		t.Fatal("late disconnect after return")
	}
}

func TestFileSwitchWithLostDisconnect(t *testing.T) {
	r := testRegistry(t, t.TempDir(), nil)
	root := r.cfg.exchange
	// Configure 100 as a permanent file lane instead of the fixture HTTP route.
	r.cfg.httpChannel = ""
	r.cfg.Channels = []string{"100"}
	r.bindings["100"] = channelBinding{name: "100", file: true}
	old := newLane("100")
	old.ctx = r.ctx
	old.fileChannel = true
	r.lanes["100"] = old
	if err := os.MkdirAll(filepath.Join(root, "100"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := old.startSession(root, r.j); err != nil {
		t.Fatal(err)
	}
	old.available.Store(true)
	id, db, first := uuid.NewString(), strings.Repeat("a", 64), uuid.NewString()
	bind := func(channel, instance, attempt string) {
		t.Helper()
		if _, reason := r.bind(channel, db, instance, attempt, true, time.Now()); reason != "" {
			t.Fatal(reason)
		}
	}
	bind("100", id, first)
	bind("100", uuid.NewString(), uuid.NewString())
	cmd := testRead("ВЫБРАТЬ 100 КАК Ответ")
	wait := sendLocal(t, old, cmd, false)
	markClaim(t, old, cmd.id)
	// No close notification reached the proxy. The old delivery must retain
	// its original directory, even if this instance returns on a new attempt.
	bind("101", id, uuid.NewString())
	next := r.lanes["101"]
	if _, reason := r.bind("101", strings.Repeat("b", 64), uuid.NewString(), uuid.NewString(), true, time.Now()); reason != "channel_conflict" {
		t.Fatal(reason)
	}
	bind("100", id, uuid.NewString())
	bind("101", id, uuid.NewString())
	if r.lanes["101"] != next || r.lanes["100"] != old || len(old.registration.forms) != 2 || old.registration.forms[id].attempt == first {
		t.Fatal("route changed")
	}
	respond(t, old.directory, cmd.id, true)
	if err := old.reconcile(root, r.j); err != nil {
		t.Fatal(err)
	}
	expect(t, wait, "success", true)
	dispatchCount(t, r.j, "SELECT count(*) FROM file_dispatch WHERE channel='100' AND state='finished'", 1)
	dispatchCount(t, r.j, "SELECT count(*) FROM file_dispatch WHERE channel='101'", 0)
	if next.channelStatus()["active"] != nil {
		t.Fatal("late file delivery leaked")
	}
}

func TestRegistrationSimultaneous(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		r := testRegistry(t, t.TempDir(), nil)
		old := newLane("ALPHA")
		r.lanes[old.name] = old
		if !r.claimLegacy(old, old.legacy) {
			t.Fatal("old client refused")
		}
		if _, reason := r.bind("alpha", strings.Repeat("c", 64), uuid.NewString(), uuid.NewString(), true, time.Now()); reason != "channel_conflict" {
			t.Fatal(reason)
		}
	})
	r := testRegistry(t, t.TempDir(), nil)
	reasons := make(chan string, 2)
	for _, name := range []string{"Session", "session"} {
		go func() {
			_, reason := r.bind(name, strings.Repeat("c", 64), uuid.NewString(), uuid.NewString(), false, time.Now())
			reasons <- reason
		}()
	}
	a, b := <-reasons, <-reasons
	if a+b != "channel_conflict" {
		t.Fatal(a, b)
	}
}
