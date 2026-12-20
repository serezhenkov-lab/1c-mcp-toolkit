package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

func TestStatusWithoutDisk(t *testing.T) {
	root, l, j := localFixture(t)
	l.fileChannel = true
	cmd := testRead("ВЫБРАТЬ 1 КАК Секрет")
	result := sendLocal(t, l, cmd, false)
	markClaim(t, l, cmd.id)
	if err := l.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	first := l.status()
	if first["active"].(object)["stage"] != "claimed" || first["last_seen_at"] == nil {
		t.Fatal(first)
	}
	if err := l.reconcile(root, j); err != nil || l.status()["last_seen_at"] != first["last_seen_at"] {
		t.Fatal("stale contact")
	}
	control := fileJob("restart_1c_session")
	ctl := sendLocal(t, l, control, false)
	markClaim(t, l, control.id)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); l.send(ctx, testRead("ВЫБРАТЬ 3")) }()
	for end := time.Now().Add(time.Second); l.status()["queued_count"] == 0 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	l.owner.Lock()
	l.mutex.Lock()
	l.diag.ioSince = time.Now().Add(-time.Minute)
	l.mutex.Unlock()
	checked := make(chan object, 1)
	go func() {
		overview := (*channelDirectory)(nil)
		if overview.list(l)["channel_count"] != 1 {
			checked <- object{}
			return
		}
		checked <- l.channelStatus()
	}()
	select {
	case r := <-checked:
		raw, _ := json.Marshal(r)
		if strings.Contains(string(raw), "Секрет") || r["admission"] != "checking" || r["queued_count"] != 1 || r["awaiting_result_count"] != 2 || r["control"].(object)["command_id"] != control.id {
			t.Fatal(r)
		}
	case <-time.After(time.Second):
		t.Fatal("status waited for file I/O")
	}
	if got, _ := l.send(ctx, testRead("ВЫБРАТЬ 9")); got["error"] != "file_channel_blocked" {
		t.Fatal(got)
	}
	cancel()
	<-done
	l.owner.Unlock()
	respond(t, l.directory, control.id, true)
	if err := l.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	expect(t, ctl, "success", true)
	if r := l.status(); r["awaiting_result_count"] != 1 || r["queued_count"] != 0 || r["active"].(object)["command_id"] != cmd.id {
		t.Fatal(r)
	}
	respond(t, l.directory, cmd.id, true)
	if err := l.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	expect(t, result, "success", true)
}

func TestStatusQuota(t *testing.T) {
	_, l, j := localFixture(t)
	l.fileChannel = true
	a := lookupArgs{RequestID: "private-key", Code: "secret", ExecutionContext: "server"}
	id, _, err := j.reserve(l, a, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = j.db.Exec("UPDATE operations SET result_bytes=67108864"); err != nil {
		t.Fatal(err)
	}
	b := a
	b.RequestID = "other"
	if r, e := j.submit(context.Background(), l, b); e != nil || r["error"] != "operation_quota_exceeded" {
		t.Fatal(r, e)
	}
	l.gate(true, "")
	if r, e := j.submit(context.Background(), l, a); e != nil || r["operation_id"] != id {
		t.Fatal(r, e)
	}
	a.Code = "different"
	if r, e := j.submit(context.Background(), l, a); e != nil || r["error"] != "request_conflict" {
		t.Fatal(r, e)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)
}

func TestReviewRestrictions(t *testing.T) {
	for _, late := range []bool{false, true} {
		root, l, j := localFixture(t)
		l.fileChannel = true
		old := l.directory
		cmd := testRead("ВЫБРАТЬ 8")
		wait := sendLocal(t, l, cmd, true)
		markClaim(t, l, cmd.id)
		if err := l.reconcile(root, j); err != nil {
			t.Fatal(err)
		}
		expect(t, wait, "error", "delivery_unknown")
		s := l.status()
		q := reviewRequest{Channel: l.name, ID: cmd.id, Session: s["recovery"].(object)["session"].(string), Generation: s["generation"].(int64), Revision: s["decision_version"].(int64), Check: 27, SessionStopped: true, JobsStopped: true, DataChecked: true}
		review := func(q reviewRequest) string { return l.review(q, "owner", "owner") }
		if l.review(q, "other", "owner") != "unauthorized" {
			t.Fatal("foreign identity")
		}
		for _, mutate := range []func(*reviewRequest){
			func(p *reviewRequest) { p.Generation-- }, func(p *reviewRequest) { p.Revision-- }, func(p *reviewRequest) { p.ID = uuid.NewString() },
			func(p *reviewRequest) { p.Channel = "beta" }, func(p *reviewRequest) { p.Session = uuid.NewString() }, func(p *reviewRequest) { p.JobsStopped = false },
		} {
			bad := q
			mutate(&bad)
			if review(bad) == "reviewed" {
				t.Fatal(bad)
			}
		}
		handle, err := exclusive(root + "/" + l.name)
		if err != nil {
			t.Fatal(err)
		}
		got := review(q)
		windows.CloseHandle(handle)
		if got != "executor_unavailable" {
			t.Fatal(got)
		}
		if late {
			respond(t, old, cmd.id, true)
			if review(q) == "reviewed" {
				t.Fatal("late receipt lost")
			}
			dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='finished'", 1)
			dispatchCount(t, j, "SELECT count(*) FROM file_review", 0)
			continue
		}
		if got = review(q); got != "reviewed" {
			t.Fatal(got)
		}
		if review(q) == "reviewed" {
			t.Fatal("duplicate review")
		}
		dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='unknown'", 1)
		fresh := newLane(l.name)
		fresh.fileChannel = true
		fresh.localRecovery = true
		if err = fresh.reconcile(root, j); err != nil || fresh.status()["admission"] != "open" {
			t.Fatal(err)
		}
		if r, _ := fresh.send(context.Background(), testRead("ВЫБРАТЬ 8")); r["error"] != "file_repeat_blocked" {
			t.Fatal(r)
		}
	}
}

func TestReviewACL(t *testing.T) {
	h, owner, err := reviewPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount != 1 {
		t.Fatal("unexpected DACL", err)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err = windows.GetAce(acl, 0, &ace); err != nil {
		t.Fatal(err)
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || sid.String() != owner {
		t.Fatal("unexpected grantee")
	}
	if got := reviewMessage(nil, "S-1-0-0", owner, nil); got != "unauthorized" {
		t.Fatal(got)
	}
}
