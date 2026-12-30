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

func TestRegistrationFileSlowRestart(t *testing.T) {
	for _, tc := range []struct {
		name, tool, stage string
	}{
		{"claimed", "restart_1c_session", "claimed"},
		{"unclaimed", "restart_1c_session", "published"},
		{"expired", "restart_1c_session", "claimed"},
		{"other", "execute_query", "claimed"},
		{"control", "restart_1c_session", "claimed"},
		{"left", "restart_1c_session", "claimed"},
		{"wrong receipt", "restart_1c_session", "claimed"},
		{"same form", "restart_1c_session", "claimed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRegistry(t, t.TempDir(), nil)
			now := time.Now()
			db, old, attempt := strings.Repeat("1", 64), uuid.NewString(), uuid.NewString()
			if _, why := r.bind("Alpha", db, old, attempt, true, now); why != "" {
				t.Fatal(why)
			}
			l := r.lanes["Alpha"]
			for end := time.Now().Add(5 * time.Second); !l.available.Load(); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("file worker did not initialize")
				}
			}
			receipt := r.receipt("Alpha", old, attempt)
			next := now.Add(registrationTTL + time.Second)
			l.mutex.Lock()
			j := &job{id: uuid.NewString(), tool: tc.tool, stage: tc.stage, dispatched: true,
				epoch: l.epoch, forms: map[string]string{old: receipt}, deadline: now.Add(startBudget)}
			l.active = j
			if tc.name == "control" {
				l.control = &job{tool: "restart_1c_session"}
			}
			if tc.name == "expired" {
				j.deadline = next
			}
			if tc.name == "wrong receipt" {
				j.forms[old] = uuid.NewString()
			}
			l.mutex.Unlock()
			if tc.name == "left" {
				r.leave("Alpha", old, attempt, receipt, true)
			}
			id, a := uuid.NewString(), uuid.NewString()
			if tc.name == "same form" {
				id = old
			}
			if _, why := r.bind("Alpha", strings.Repeat("2", 64), id, a, true, next); why != "channel_conflict" {
				t.Fatal("foreign database", why)
			}
			_, why := r.bind("Alpha", db, id, a, true, next)
			if tc.name != "claimed" {
				if why != "reconciliation_required" {
					t.Fatal("unexpected admission", why)
				}
				return
			}
			if why != "" || r.receipt("Alpha", id, a) == "" || r.receipt("Alpha", old, attempt) != "" {
				t.Fatal("restart handoff", why)
			}
			l.mutex.Lock()
			defer l.mutex.Unlock()
			if l.active != j || l.targetPresentLocked(j, next) || len(l.registration.forms) != 1 {
				t.Fatal("restart was released or retargeted")
			}
		})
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

func TestDynamicChannelRoundTrip(t *testing.T) {
	r := testRegistry(t, t.TempDir(), nil)
	db, id := strings.Repeat("a", 64), uuid.NewString()
	probe, err := readObject(filepath.Join(r.folder, "probe.json"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	var old *lane
	for _, file := range []bool{false, true, false, true, false} {
		attempt := uuid.NewString()
		_, why := r.bind("Alpha", db, id, attempt, file, time.Now())
		if why != "" {
			t.Fatal(file, why)
		}
		l := r.lanes["Alpha"]
		if l.fileChannel != file || old != nil && (!old.retired || old == l) {
			t.Fatal("old route not retired")
		}
		old = l
		receipt := r.receipt("Alpha", id, attempt)
		if receipt == "" || r.leave("Alpha", id, attempt, uuid.NewString(), file) != "stale_attempt" {
			t.Fatal("lease")
		}
		if _, why = r.bind("Alpha", db, id, uuid.NewString(), !file, time.Now()); why == "" {
			t.Fatal("taken while busy")
		}
		if file {
			request := uuid.NewString()
			body := object{"request": request, "version": 1, "channel": "Alpha", "instance": id, "attempt": attempt, "epoch": probe["epoch"], "lease": receipt}
			if err := publish(filepath.Join(r.folder, request+".leave.json"), body); err != nil {
				t.Fatal(err)
			}
			end := time.Now().Add(6 * time.Second)
			for {
				reply, err := readObject(filepath.Join(r.folder, request+".reply.json"), 4096)
				if err == nil {
					if reply["state"] != "released" || reply["lease"] != receipt {
						t.Fatal(reply)
					}
					break
				}
				if time.Now().After(end) {
					t.Fatal(err)
				}
				time.Sleep(30 * time.Millisecond)
			}
		} else {
			req := httptest.NewRequest("POST", "/1c/disconnect?channel=Alpha", nil)
			req.Header.Set("X-Toolkit-Instance", id)
			req.Header.Set("X-Toolkit-Attempt", attempt)
			req.Header.Set("X-Toolkit-Lease", receipt)
			rec := httptest.NewRecorder()
			r.disconnect(rec, req)
			if rec.Header().Get("X-Toolkit-Release") != "released" {
				t.Fatal(rec.Header())
			}
		}
		if got := r.leave("Alpha", id, attempt, receipt, file); got != "already_absent" {
			t.Fatal(got)
		}
		if _, why = r.bind("Alpha", db, id, attempt, file, time.Now()); why != "stale_attempt" {
			t.Fatal("stale", why)
		}
	}
}

func TestHTTPLeaseLateAnswer(t *testing.T) {
	r := testRegistry(t, t.TempDir(), nil)
	now := time.Now()
	id, db, a := uuid.NewString(), strings.Repeat("b", 64), uuid.NewString()
	bind := func(attempt string, at time.Time) string {
		t.Helper()
		if _, why := r.bind("Alpha", db, id, attempt, false, at); why != "" {
			t.Fatal(why)
		}
		return r.receipt("Alpha", id, attempt)
	}
	first := bind(a, now)
	if bind(a, now.Add(registrationTTL)) != first {
		t.Fatal("lost registration after network gap")
	}
	b := uuid.NewString()
	second := bind(b, now.Add(registrationTTL))
	l := r.lanes["Alpha"]
	j := &job{id: uuid.NewString(), done: make(chan object, 1), completed: make(chan struct{})}
	l.slot <- struct{}{}
	l.active = j
	if _, ok := l.pollForm(t.Context(), "", 0, id, first, true); ok {
		t.Fatal("stale long poll received command")
	}
	if _, ok := l.pollForm(t.Context(), "", 0, id, second, true); !ok {
		t.Fatal("expected dispatch")
	}
	if state := r.leave("Alpha", id, b, second, false); state != "reconciling" {
		t.Fatal(state)
	}
	if _, why := r.bind("Alpha", db, id, uuid.NewString(), true, now); why == "" {
		t.Fatal("handoff during delivery")
	}
	result := func(receipt string) bool { return l.finishFrom(object{"id": j.id, "success": true}, "", receipt) }
	if result("") || result(first) || !result(second) || result(second) {
		t.Fatal("wrong or duplicate result")
	}
	if _, why := r.bind("Alpha", db, id, uuid.NewString(), true, now); why != "" {
		t.Fatal(why)
	}
}

func TestLeaveRetryAndExpiry(t *testing.T) {
	r := testRegistry(t, t.TempDir(), nil)
	now := time.Now()
	db, id, a := strings.Repeat("c", 64), uuid.NewString(), uuid.NewString()
	join := func(id, attempt string, at time.Time) string {
		t.Helper()
		if _, why := r.bind("Alpha", db, id, attempt, true, at); why != "" {
			t.Fatal(why)
		}
		return r.receipt("Alpha", id, attempt)
	}
	receipt := join(id, a, now)
	probe, err := readObject(filepath.Join(r.folder, "probe.json"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	request := uuid.NewString()
	leave := func(epoch string) string {
		t.Helper()
		path := filepath.Join(r.folder, request+".leave.json")
		body := object{"request": request, "version": 1, "channel": "Alpha", "instance": id, "attempt": a, "epoch": epoch, "lease": receipt}
		if err := publish(path, body); err != nil {
			t.Fatal(err)
		}
		r.acceptLeave(request, probe["epoch"].(string))
		replyPath := filepath.Join(r.folder, request+".reply.json")
		reply, err := readObject(replyPath, 4096)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.Remove(replyPath); err != nil {
			t.Fatal(err)
		}
		return reply["state"].(string)
	}
	epoch := probe["epoch"].(string)
	if leave(uuid.NewString()) != "stale_epoch" || leave(epoch) != "released" || leave(epoch) != "already_absent" {
		t.Fatal("unexpected reply")
	}
	b := uuid.NewString()
	next := join(id, b, now)
	if leave(epoch) != "stale_attempt" || r.receipt("Alpha", id, b) != next {
		t.Fatal("late exit removed fresh lease")
	}
	other, otherAttempt := uuid.NewString(), uuid.NewString()
	join(other, otherAttempt, now.Add(10*time.Second))
	if r.leave("Alpha", id, b, next, true) != "other_forms" {
		t.Fatal("other form lost")
	}
	if _, why := r.bind("Alpha", db, id, uuid.NewString(), false, now.Add(registrationTTL)); why != "channel_conflict" {
		t.Fatal(why)
	}
	if _, why := r.bind("Alpha", db, id, uuid.NewString(), false, now.Add(registrationTTL+10*time.Second)); why != "" {
		t.Fatal(why)
	}
}

func TestPermanentChannelHandoff(t *testing.T) {
	for _, initialFile := range []bool{false, true} {
		t.Run(map[bool]string{true: "files", false: "http"}[initialFile], func(t *testing.T) {
			r := testRegistry(t, t.TempDir(), nil)
			name := "100"
			var parked *lane
			if initialFile {
				name = "Configured"
				parked = newLane(name)
				parked.fileChannel = true
				r.lanes[name] = parked
				r.configuredFiles = map[string]*lane{name: parked}
				r.bindings["configured"] = channelBinding{name: name, file: true}
			}
			id, db := uuid.NewString(), strings.Repeat("a", 64)
			for _, file := range []bool{initialFile, !initialFile, initialFile} {
				a := uuid.NewString()
				b, why := r.bind(name, db, id, a, file, time.Now())
				if why != "" || b.dynamic || b.file != file {
					t.Fatal(b, why)
				}
				l := r.lanes[name]
				if l.fileChannel != file || initialFile && file && l != parked {
					t.Fatal("lost configured worker")
				}
				if state := r.leave(name, id, a, r.receipt(name, id, a), file); state != "released" {
					t.Fatal(state)
				}
				var stored, temporary bool
				if err := r.j.db.QueryRow("SELECT file,dynamic FROM channel_binding WHERE name=?", name).Scan(&stored, &temporary); err != nil || stored != initialFile || temporary {
					t.Fatal(err, stored, temporary)
				}
			}
		})
	}
}

func TestLeaveCancelsUndeliveredHTTP(t *testing.T) {
	r := testRegistry(t, t.TempDir(), nil)
	id, attempt := uuid.NewString(), uuid.NewString()
	if _, why := r.bind("100", strings.Repeat("a", 64), id, attempt, false, time.Now()); why != "" {
		t.Fatal(why)
	}
	l := r.lanes["100"]
	cmd := &job{id: uuid.NewString(), tool: "execute_query", done: make(chan object, 1)}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan object, 1)
	go func() { reply, _ := l.send(ctx, cmd); done <- reply }()
	select {
	case <-l.ready:
	case <-ctx.Done():
		t.Fatal("not queued")
	}
	r.leave("100", id, attempt, r.receipt("100", id, attempt), false)
	select {
	case result := <-done:
		if result["started"] != false || result["error"] != "consumer_changed" || l.active != nil {
			t.Fatal(result)
		}
	case <-ctx.Done():
		t.Fatal("queue retained")
	}
}

func TestHandoffDoesNotHoldRegistryDuringScan(t *testing.T) {
	r := testRegistry(t, t.TempDir(), nil)
	db, id, a := strings.Repeat("a", 64), uuid.NewString(), uuid.NewString()
	if _, why := r.bind("Alpha", db, id, a, true, time.Now()); why != "" {
		t.Fatal(why)
	}
	r.leave("Alpha", id, a, r.receipt("Alpha", id, a), true)
	l := r.lanes["Alpha"]
	l.owner.Lock()
	done := make(chan string, 2)
	bind := func(name string) {
		_, why := r.bind(name, db, id, uuid.NewString(), false, time.Now())
		done <- name + why
	}
	go bind("Alpha")
	go bind("Beta")
	select {
	case name := <-done:
		l.owner.Unlock()
		if name != "Beta" {
			t.Fatal(name)
		}
	case <-time.After(3 * time.Second):
		l.owner.Unlock()
		t.Fatal("neighbor blocked by scan")
	}
	if name := <-done; name != "Alpha" {
		t.Fatal(name)
	}
}

func TestRenewalCrossesFileLeave(t *testing.T) {
	reg, h := openUnifiedStand(t, t.TempDir())
	m := testHello()
	probe, err := readObject(filepath.Join(reg.folder, "probe.json"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	renew := func() object {
		id := uuid.NewString()
		body := object{"version": 1, "channel": m.Channel, "instance": m.Instance, "database_id": m.DB, "attempt": id, "connection_attempt": m.Attempt, "probe": probe["id"]}
		if err := publish(filepath.Join(reg.folder, id+".join.json"), body); err != nil {
			t.Fatal(err)
		}
		for until := time.Now().Add(6 * time.Second); time.Now().Before(until); time.Sleep(30 * time.Millisecond) {
			if reply, err := readObject(filepath.Join(reg.folder, id+".reply.json"), 4096); err == nil {
				if reply["attempt"] != id {
					t.Fatal("wrong reply")
				}
				return reply
			}
		}
		t.Fatal("registration timeout")
		return nil
	}
	first := renew()
	lease, ok := first["lease"].(string)
	if !ok || first["connection_attempt"] != m.Attempt {
		t.Fatal("no connection lease")
	}
	second := renew()
	if second["lease"] != lease || second["connection_attempt"] != m.Attempt {
		t.Fatal("renewal displaced original connection")
	}
	if got := reg.leave(m.Channel, m.Instance, m.Attempt, lease, true); got != "released" {
		t.Fatal(got)
	}
	if late := renew(); late["error"] != "stale_attempt" {
		t.Fatal("late renewal reactivated a closed form")
	}
	m.Attempt = uuid.NewString()
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
}
