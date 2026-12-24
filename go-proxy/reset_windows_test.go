package main

import (
	"context"
	"golang.org/x/sys/windows"
	"path/filepath"
	"testing"
	"time"
)

func resetForTest(t *testing.T, l *lane) string {
	t.Helper()
	l.owner.Lock()
	defer l.owner.Unlock()
	l.mutex.Lock()
	finish := startReset(l, "")
	l.mutex.Unlock()
	if finish == nil {
		t.Fatal("rejected")
	}
	return finish()
}
func TestOperatorResetHTTP(t *testing.T) {
	l := newLane("a")
	other := newLane("b")
	send := func(l *lane) *job {
		cmd := testRead("ВЫБРАТЬ 1")
		cmd.epoch = l.epoch
		go l.send(t.Context(), cmd)
		select {
		case <-l.ready:
		case <-time.After(time.Second):
			t.Fatal("no request")
		}
		return cmd
	}
	old := send(l)
	neighbor := send(other)
	if _, ok := l.poll(t.Context(), ""); !ok {
		t.Fatal()
	}
	queued := testRead("ВЫБРАТЬ 2")
	done := make(chan object, 1)
	go func() { reply, _ := l.send(t.Context(), queued); done <- reply }()
	for until := time.Now().Add(time.Second); l.status()["queued_count"] != 1; {
		if time.Now().After(until) {
			t.Fatal("queue")
		}
		time.Sleep(time.Millisecond)
	}
	if resetForTest(t, l) != "reset_unknown" {
		t.Fatal()
	}
	expect(t, done, "error", "consumer_changed")
	next := send(l)
	if l.finish(object{"id": old.id, "success": true}, "") {
		t.Fatal("late response")
	}
	for lane, cmd := range map[*lane]*job{l: next, other: neighbor} {
		body, ok := lane.poll(context.Background(), "")
		if !ok || body["id"] != cmd.id || !lane.finish(object{"id": cmd.id, "success": true}, "") {
			t.Fatal(body)
		}
	}
}

func TestOperatorResetRequestKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operations.sqlite3")
	j, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if j != nil {
			j.close()
		}
	}()
	l := newLane("http")
	l.available.Store(true)
	a := lookupArgs{RequestID: "once", Code: "Результат = 42;", ExecutionContext: "server"}
	first, err := j.submit(t.Context(), l, a)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	job, ok := l.poll(ctx, "")
	if !ok || job["id"] != first["operation_id"] {
		t.Fatal(job, first)
	}
	if resetForTest(t, l) != "reset_unknown" {
		t.Fatal("expected unknown")
	}
	if l.finish(object{"id": job["id"], "success": true}, "") {
		t.Fatal("late receipt accepted")
	}
	j.close()
	j, err = openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	next := newLane("http")
	next.available.Store(true)
	retry, err := j.submit(ctx, next, a)
	if err != nil || retry["status"] != "unknown" || retry["operation_id"] != job["id"] || next.status()["queued_count"] != 0 {
		t.Fatal(retry, err)
	}
}

func TestOperatorResetDVC(t *testing.T) {
	h := testDVCHub(t)
	w := localDVC(t, h)
	m := testHello()
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[m.Channel]
	done := make(chan object, 1)
	query := object{"query": "ВЫБРАТЬ 42", "request_id": "reset-probe"}
	go func() { done <- r.invoke(t.Context(), "execute_query", query) }()
	req := receiveDVC(t, w, dRequest)
	r.mu.Lock()
	ok := resetAction().dvcResetLocked(r)
	r.mu.Unlock()
	if !ok {
		t.Fatal("not accepted")
	}
	select {
	case out := <-done:
		if out["status"] != "unknown" || out["operation_id"] != req["operation_id"] {
			t.Fatal(out)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("DVC session still open")
	}
	*m.Resume = true
	next := localDVC(t, h)
	newGen := boundDVC(t, h, next, m, keyDVC(req))
	if newGen == gen {
		t.Fatal("reused generation")
	}
	receiveDVC(t, next, dResume)
	resultDVC(t, next, newGen, req, "42")
	readyDVC(t, h, next, newGen)
	out := r.invoke(t.Context(), "get_operation_by_request_id", object{"request_id": "reset-probe"})
	if out["operation_id"] != req["operation_id"] || out["status"] != "succeeded" {
		t.Fatal(out)
	}
}
func TestOperatorResetFile(t *testing.T) {
	for _, mode := range []string{"unclaimed", "claimed", "locked"} {
		t.Run(mode, func(t *testing.T) {
			root, l, j := localFixture(t)
			l.fileChannel = true
			old := l.directory
			cmd := testRead("ВЫБРАТЬ 1")
			done := sendLocal(t, l, cmd, false)
			if mode != "unclaimed" {
				markClaim(t, l, cmd.id)
			} else {
				l.localRecovery = false
			}
			if mode == "locked" {
				h, e := exclusive(filepath.Dir(old))
				if e != nil {
					t.Fatal(e)
				}
				defer windows.CloseHandle(h)
			}
			result := resetForTest(t, l)
			if mode == "unclaimed" {
				expect(t, done, "started", false)
				if result != "reset" || l.reconcile(root, j) != nil || l.isBlocked() {
					t.Fatal(result)
				}
			} else {
				expect(t, done, "error", "delivery_unknown")
				if result != "verification_required" || mode == "locked" && !l.isBlocked() || mode == "claimed" && l.directory == old {
					t.Fatal(result)
				}
			}
		})
	}
}
