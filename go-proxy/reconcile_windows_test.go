package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

func localFixture(t *testing.T) (string, *lane, *journal) {
	t.Helper()
	root := t.TempDir()
	l, j := dispatchFixture(t, root)
	l.localRecovery = true
	return root, l, j
}
func testRead(q string) *job {
	cmd := fileJob("execute_query")
	cmd.args = object{"query": q}
	return cmd
}
func sendLocal(t *testing.T, l *lane, cmd *job, expired bool) <-chan object {
	t.Helper()
	cmd.epoch = l.epoch
	if expired {
		cmd.deadline = time.Now().Add(-time.Minute)
	}
	result := make(chan object, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { out, _ := l.send(ctx, cmd); result <- out }()
	waitRequest(t, l, cmd.id)
	return result
}
func expect(t *testing.T, result <-chan object, field string, want any) {
	t.Helper()
	select {
	case got := <-result:
		if got[field] != want {
			t.Fatalf("want %v, got %v", want, got)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter not completed")
	}
}
func respond(t *testing.T, dir, id string, success bool) {
	t.Helper()
	if err := publish(filepath.Join(dir, id+".response.json"), object{"id": id, "success": success}); err != nil {
		t.Fatal(err)
	}
}

func TestFileClaimBetweenListingAndStat(t *testing.T) {
	for _, scenario := range []string{"claimed", "response", "missing", "tampered", "conflict", "fenced", "second_change"} {
		t.Run(scenario, func(t *testing.T) {
			_, l, j := localFixture(t)
			cmd := testRead("ВЫБРАТЬ 1")
			wait := sendLocal(t, l, cmd, false)
			l.owner.Lock()
			defer l.owner.Unlock()
			records, err := l.outstanding()
			if err != nil || len(records) != 1 {
				t.Fatal(records, err)
			}
			prefix := filepath.Join(l.directory, cmd.id)
			if scenario == "conflict" {
				respond(t, l.directory, cmd.id, true)
			}
			list, err := entries(l.directory)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "missing" {
				if err = os.Remove(prefix + ".request.json"); err != nil {
					t.Fatal(err)
				}
			} else {
				markClaim(t, l, cmd.id)
			}
			if scenario == "tampered" {
				if err = os.WriteFile(prefix+".running", []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "response" {
				respond(t, l.directory, cmd.id, true)
			}
			claimed := ""
			if scenario == "second_change" {
				claimed = cmd.id
			}
			_, err = l.inspectSnapshot(l.directory, records, scenario == "fenced", list, claimed)
			switch scenario {
			case "claimed":
				if err != nil {
					t.Fatal(err)
				}
				dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='published' AND receipt=''", 1)
			case "response":
				if err != nil {
					t.Fatal(err)
				}
				expect(t, wait, "success", true)
				dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='finished' AND cleaned=1", 1)
			default:
				if err == nil {
					t.Fatal("unproven claim accepted")
				}
				dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE receipt=''", 1)
			}
			dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 1)
		})
	}
}

func TestRecoveryMatrix(t *testing.T) {
	root, l, j := localFixture(t)
	old := l.directory
	first := testRead("ВЫБРАТЬ 2 КАК Значение")
	wait := sendLocal(t, l, first, true)
	markClaim(t, l, first.id)
	lock, err := exclusive(filepath.Dir(old))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = exclusive(filepath.Dir(old)); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatal(err)
	}
	if err = l.reconcile(root, j); err == nil || l.directory != old || !l.isBlocked() {
		t.Fatal("ignored busy executor")
	}
	windows.CloseHandle(lock)
	if err = l.reconcile(root, j); err != nil || old == l.directory || l.restricted == "" {
		t.Fatal(err)
	}
	expect(t, wait, "error", "delivery_unknown")
	for _, test := range []struct {
		cmd  *job
		want string
	}{
		{testRead(" выбрать  2 как Ответ "), "file_repeat_blocked"},
		{testRead("ВЫБРАТЬ 1 ИЗ Справочник.Товары ДЛЯ ИЗМЕНЕНИЯ"), "file_channel_read_only"},
		{testRead("ВЫБРАТЬ 1; ВЫБРАТЬ 2"), "file_channel_read_only"},
		{fileJob("execute_code"), "file_channel_read_only"},
		{fileJob("restart_1c_session"), "file_channel_read_only"},
	} {
		test.cmd.epoch = l.epoch
		if got, e := l.send(context.Background(), test.cmd); e != nil || got["error"] != test.want {
			t.Fatal(got, e)
		}
	}
	stale := fileJob("_debug_file_bind")
	if got, e := l.send(context.Background(), stale); e != nil || got["error"] != "consumer_changed" {
		t.Fatal(got, e)
	}
	request, _ := http.NewRequest("POST", "http://localhost", http.NoBody)
	if _, e := (dbgsFileTransport{lane: l, dir: old}).RoundTrip(request); e == nil || e.Error() != "consumer_changed" {
		t.Fatal(e)
	}
	next := testRead("ВЫБРАТЬ 1")
	response := sendLocal(t, l, next, false)
	markClaim(t, l, next.id)
	respond(t, l.directory, next.id, true)
	if err = l.reconcile(root, j); err != nil || l.restricted == "" {
		t.Fatal(err)
	}
	expect(t, response, "success", true)
	lost := testRead("ВЫБРАТЬ 3")
	wait = sendLocal(t, l, lost, true)
	markClaim(t, l, lost.id)
	if err = l.reconcile(root, j); !errors.Is(err, uncertain) || !l.isBlocked() {
		t.Fatal(err)
	}
	expect(t, wait, "error", "delivery_unknown")
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='unknown'", 2)
	fresh := newLane(l.name)
	fresh.localRecovery = true
	if err = fresh.reconcile(root, j); err == nil || !fresh.isBlocked() {
		t.Fatal("lost restriction")
	}
	respond(t, old, first.id, true)
	if err = fresh.reconcile(root, j); err != nil || fresh.restricted == "" {
		t.Fatal(err)
	}
}

func TestLateReceiptDuringNewJob(t *testing.T) {
	root, l, j := localFixture(t)
	old := l.directory
	lost := testRead("ВЫБРАТЬ 7")
	wait := sendLocal(t, l, lost, true)
	markClaim(t, l, lost.id)
	if err := l.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	expect(t, wait, "error", "delivery_unknown")
	next := testRead("ВЫБРАТЬ 1")
	live := sendLocal(t, l, next, false)
	markClaim(t, l, next.id)
	for i := 0; i < 12; i++ {
		respond(t, old, lost.id, true)
		l.nextAudit = time.Time{}
		l.history = ""
		if err := l.reconcile(root, j); err != nil || l.restricted != "" || l.active != next {
			t.Fatal(i, err)
		}
	}
	respond(t, old, lost.id, false)
	l.nextAudit = time.Time{}
	l.history = ""
	if err := l.reconcile(root, j); err == nil || !l.isBlocked() || l.active != next {
		t.Fatal("conflicting receipt")
	}
	select {
	case <-live:
		t.Fatal("late response completed another id")
	default:
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE reason='conflict'", 1)
	respond(t, l.directory, next.id, true)
	if err := l.reconcile(root, j); err == nil || !l.isBlocked() {
		t.Fatal("conflict lost")
	}
	expect(t, live, "success", true)
}

func TestWithdrawalAndRepair(t *testing.T) {
	for _, claim := range []bool{true, false} {
		root, l, j := localFixture(t)
		args := lookupArgs{RequestID: "key", Code: "test", ExecutionContext: "server"}
		id, _, err := j.reserve(l, args, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		cmd := fileJob("execute_code")
		cmd.id = id
		cmd.journal = j
		wait := sendLocal(t, l, cmd, true)
		old := l.directory
		if claim {
			markClaim(t, l, id)
			path := filepath.Join(old, id+".fence.json")
			if err = os.WriteFile(path, []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
			if err = l.reconcile(root, j); err == nil || !l.isBlocked() {
				t.Fatal("bad fence")
			}
			markClaim(t, l, id)
			if err = l.reconcile(root, j); err == nil || !l.isBlocked() {
				t.Fatal("write permitted")
			}
			expect(t, wait, "error", "delivery_unknown")
			if r, e := j.submit(context.Background(), l, args); e != nil || r["status"] != "unknown" || r["operation_id"] != id {
				t.Fatal(r, e)
			}
			respond(t, old, id, true)
			if err = l.reconcile(root, j); err != nil || l.isBlocked() {
				t.Fatal(err)
			}
			dispatchCount(t, j, "SELECT count(*) FROM operations WHERE state='succeeded'", 1)
		} else {
			if err = l.reconcile(root, j); err != nil || l.isBlocked() {
				t.Fatal(err)
			}
			expect(t, wait, "started", false)
			if err = l.reconcile(root, j); err != nil {
				t.Fatal(err)
			}
			dispatchCount(t, j, "SELECT count(*) FROM operations WHERE state='failed'", 1)
			dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE reason='withdrawn' AND cleaned=1", 1)
		}
		dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 1)
	}
}

func TestInterruptedRotation(t *testing.T) {
	for step := 0; step <= 5; step++ {
		root, l, j := localFixture(t)
		old := l.directory
		sid := filepath.Base(old)
		channel := filepath.Dir(old)
		target := uuid.NewString()
		next := filepath.Join(channel, target)
		if _, err := j.db.Exec("UPDATE file_channel SET target=?", target); err != nil {
			t.Fatal(err)
		}
		if step >= 1 {
			if err := os.Mkdir(next, 0700); err != nil {
				t.Fatal(err)
			}
		}
		if step >= 2 {
			if err := publish(filepath.Join(next, "session.json"), object{"version": 1, "channel": l.name}); err != nil {
				t.Fatal(err)
			}
		}
		if step >= 3 {
			if err := publish(filepath.Join(old, "retired-current.json"), object{"version": 1, "channel": l.name, "session": sid}); err != nil {
				t.Fatal(err)
			}
		}
		if step >= 4 {
			if err := publish(filepath.Join(channel, "current.json"), object{"version": 1, "channel": l.name, "session": target}); err != nil {
				t.Fatal(err)
			}
		}
		if step >= 5 {
			if err := os.Remove(filepath.Join(old, "session.json")); err != nil {
				t.Fatal(err)
			}
		}
		fresh := newLane(l.name)
		fresh.localRecovery = true
		for i := 0; i < 2; i++ {
			if err := fresh.reconcile(root, j); err != nil || fresh.directory != next || fresh.isBlocked() {
				t.Fatal(step, err)
			}
		}
		dispatchCount(t, j, "SELECT count(*) FROM file_channel WHERE generation=2 AND target=''", 1)
	}
}

func TestWaitersAndClaimRace(t *testing.T) {
	root, l, j := localFixture(t)
	for round := 0; round < 8; round++ {
		cmd := testRead("ВЫБРАТЬ 1")
		wait := sendLocal(t, l, cmd, true)
		old := l.directory
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan error, 1)
		waiter := testRead("ВЫБРАТЬ 5")
		waiter.epoch = l.epoch
		go func() { _, e := l.send(ctx, waiter); stopped <- e }()
		cancel()
		if !errors.Is(<-stopped, context.Canceled) {
			t.Fatal("waiter not cancelled")
		}
		start := make(chan struct{})
		claims := make(chan bool, 2)
		for i := 0; i < 2; i++ {
			go func() {
				<-start
				handle, e := exclusive(filepath.Dir(old))
				if e != nil {
					claims <- false
					return
				}
				prefix := filepath.Join(old, cmd.id)
				if e = os.Rename(prefix+".request.json", prefix+".running"); e != nil {
					windows.CloseHandle(handle)
					claims <- false
					return
				}
				if e = publish(prefix+".fence.json", object{"channel": l.name, "session": filepath.Base(old), "id": cmd.id, "version": 1}); e != nil {
					t.Error(e)
				}
				windows.CloseHandle(handle)
				claims <- true
			}()
		}
		close(start)
		l.reconcile(root, j)
		a, b := <-claims, <-claims
		if a && b {
			t.Fatal("two executors")
		}
		if err := l.reconcile(root, j); err != nil {
			t.Fatal(err)
		}
		if a || b {
			expect(t, wait, "error", "delivery_unknown")
			respond(t, old, cmd.id, true)
			if err := l.reconcile(root, j); err != nil {
				t.Fatal(err)
			}
		} else {
			expect(t, wait, "started", false)
		}
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 8)
}

func TestCollectorResumes(t *testing.T) {
	root, l, j := localFixture(t)
	cmd := testRead("ВЫБРАТЬ 1")
	wait := sendLocal(t, l, cmd, false)
	markClaim(t, l, cmd.id)
	path := filepath.Join(l.directory, cmd.id+".response.json")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.serveFiles(ctx, root, j) }()
	defer func() { cancel(); <-done }()
	end := time.Now().Add(3 * time.Second)
	for !l.isBlocked() && time.Now().Before(end) {
		time.Sleep(10 * time.Millisecond)
	}
	if !l.isBlocked() {
		t.Fatal("collector accepted corrupt JSON")
	}
	respond(t, filepath.Dir(path), cmd.id, true)
	select {
	case got := <-wait:
		if got["success"] != true {
			t.Fatal(got)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("collector did not resume")
	}
}

func TestCleanupAfterCommit(t *testing.T) {
	root, l, j := localFixture(t)
	cmd := testRead("ВЫБРАТЬ 1")
	wait := sendLocal(t, l, cmd, false)
	markClaim(t, l, cmd.id)
	respond(t, l.directory, cmd.id, true)
	path := filepath.Join(l.directory, cmd.id+".running")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	err = l.reconcile(root, j)
	f.Close()
	if err == nil {
		t.Fatal("cleanup unexpectedly succeeded")
	}
	expect(t, wait, "success", true)
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='finished' AND cleaned=0", 1)
	if err = l.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE cleaned=1", 1)
}

func TestProgressIsNotAResult(t *testing.T) {
	root, l, j := localFixture(t)
	args := lookupArgs{RequestID: "progress", Code: "test", ExecutionContext: "server"}
	id, _, err := j.reserve(l, args, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd := fileJob("execute_code")
	cmd.id = id
	cmd.journal = j
	wait := sendLocal(t, l, cmd, false)
	markClaim(t, l, id)
	prefix := filepath.Join(l.directory, id)
	event := object{"id": id, "lifecycle_event": "progress", "lifecycle_seq": 3, "progress": object{"phase": "executing", "completed_count": 0, "elapsed_ms": 10, "last_confirmed_step": nil}}
	if err = publish(prefix+".lifecycle.json", event); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err = l.reconcile(root, j); err != nil || l.active != cmd {
			t.Fatal(err)
		}
	}
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE state='running' AND event_seq=3 AND progress IS NOT NULL", 1)
	if err = publish(prefix+".response.json", object{"id": id, "success": false, "lifecycle_outcome": "unknown"}); err != nil {
		t.Fatal(err)
	}
	if err = l.reconcile(root, j); err == nil || !l.isBlocked() {
		t.Fatal("business ambiguity treated as delivery loss")
	}
	expect(t, wait, "success", false)
	respond(t, l.directory, id, true)
	if err = l.reconcile(root, j); err == nil || !l.isBlocked() {
		t.Fatal("overwrote unknown")
	}
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE state='unknown'", 1)
}

func TestDefaultAndUnexpectedPointer(t *testing.T) {
	root, l, j := localFixture(t)
	l.localRecovery = false
	cmd := testRead("ВЫБРАТЬ 1")
	wait := sendLocal(t, l, cmd, true)
	old := l.directory
	if err := l.reconcile(root, j); err == nil || !l.isBlocked() {
		t.Fatal("unverified recovery")
	}
	if _, err := os.Stat(filepath.Join(old, cmd.id+".request.json")); err != nil {
		t.Fatal(err)
	}
	markClaim(t, l, cmd.id)
	respond(t, old, cmd.id, true)
	if err := l.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	expect(t, wait, "success", true)
	path := filepath.Join(filepath.Dir(old), "current.json")
	if err := publish(path, object{"channel": l.name, "version": 1, "session": uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	if err := l.reconcile(root, j); err == nil || l.directory != old || !l.isBlocked() {
		t.Fatal("unexpected pointer accepted")
	}
}

func TestInterruptedWithdrawal(t *testing.T) {
	root, l, j := localFixture(t)
	cmd := testRead("ВЫБРАТЬ 2")
	cmd.deadline = time.Now().Add(-time.Minute)
	if err := l.dispatch(context.Background(), cmd, moveRequest); err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(l.directory, cmd.id)
	if err := os.Rename(prefix+".request.json", prefix+".withdrawn"); err != nil {
		t.Fatal(err)
	}
	fresh := newLane(l.name)
	fresh.localRecovery = true
	if err := fresh.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE reason='withdrawn'", 1)
}

func TestOldWaiterCannotCrossGeneration(t *testing.T) {
	root, l, j := localFixture(t)
	cmd := testRead("ВЫБРАТЬ 2")
	active := sendLocal(t, l, cmd, true)
	markClaim(t, l, cmd.id)
	waiter := testRead("ВЫБРАТЬ 1")
	blocked := make(chan object, 1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() { out, _ := l.send(ctx, waiter); blocked <- out }()
	if err := l.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	expect(t, active, "error", "delivery_unknown")
	select {
	case out := <-blocked:
		if out["error"] != "consumer_changed" && out["error"] != "file_channel_blocked" {
			t.Fatal(out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stale waiter")
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 1)
}

func TestFileLeaveClaimBoundary(t *testing.T) {
	for _, claimed := range []bool{false, true} {
		root, l, j := localFixture(t)
		l.localRecovery = false
		cmd := testRead("ВЫБРАТЬ 42")
		cmd.deadline = time.Now().Add(time.Hour)
		wait := sendLocal(t, l, cmd, false)
		if claimed {
			markClaim(t, l, cmd.id)
		}
		l.mutex.Lock()
		l.endRegistrationLocked()
		l.mutex.Unlock()
		if err := l.reconcile(root, j); err != nil {
			t.Fatal(err)
		}
		if claimed {
			select {
			case out := <-wait:
				t.Fatal("claimed job cancelled", out)
			default:
			}
			respond(t, l.directory, cmd.id, true)
			if err := l.reconcile(root, j); err != nil {
				t.Fatal(err)
			}
			expect(t, wait, "success", true)
		} else {
			expect(t, wait, "started", false)
			if _, err := os.Stat(filepath.Join(l.directory, cmd.id+".request.json")); !os.IsNotExist(err) {
				t.Fatal("request left available", err)
			}
		}
	}
}

func TestDiskLossWhileLeaving(t *testing.T) {
	root, l, j := localFixture(t)
	l.fileChannel = true
	cmd := testRead("ВЫБРАТЬ 42")
	wait := sendLocal(t, l, cmd, false)
	l.mutex.Lock()
	l.endRegistrationLocked()
	l.mutex.Unlock()
	if err := l.reconcile(filepath.Join(root, "missing"), j); err == nil || !l.isBlocked() {
		t.Fatal("missing volume treated as release")
	}
	select {
	case result := <-wait:
		t.Fatal("cancelled without proof", result)
	default:
	}
	if err := l.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	expect(t, wait, "started", false)
}
