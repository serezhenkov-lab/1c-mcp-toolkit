package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestClockRequest(t *testing.T) {
	l, _ := dispatchFixture(t, t.TempDir())
	l.fileChannel = true
	dir := l.directory
	id := uuid.NewString()
	// A cached estimate alone must not satisfy callers.
	now := time.Now()
	f := formObservation{formSignal: formSignal{Instance: id, Session: filepath.Base(dir), Seq: 1, State: "idle", Capabilities: []string{"clock_probe"}}, seen: now}
	f.measurement = clockSample{id: "cached", received: now}
	l.presence = presenceSnapshot{f.Session, map[string]formObservation{id: f}}
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	result := make(chan object, 2)
	for i := 0; i < 2; i++ {
		go func() { result <- l.requestClock(ctx) }()
	}
	for {
		l.mutex.Lock()
		joined := l.clockRequest != nil && l.clockRequest.waiters == 2
		l.mutex.Unlock()
		if joined {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// A forced probe before the regular rotation has its own timing.
	var r presenceReader
	r.scan(dir, l.name, now)
	r.scanWithClock(dir, l.name, now.Add(5*time.Second), true)
	if !r.clock.scheduled || r.clock.sent != now.Add(5*time.Second) {
		t.Fatal("forced probe skipped")
	}
	l.mutex.Lock()
	l.directory = filepath.Join(filepath.Dir(dir), uuid.NewString())
	l.pendingClockLocked(time.Now())
	l.directory = dir
	l.mutex.Unlock()
	for i := 0; i < 2; i++ {
		if got := (<-result)["error"]; got != "clock_session_changed" {
			t.Fatal(got)
		}
	}
	c, stop := context.WithCancel(ctx)
	stop()
	if l.requestClock(c)["error"] != "clock_probe_cancelled" {
		t.Fatal("cancelled request")
	}
	l.presence.forms[uuid.NewString()] = f
	if l.requestClock(ctx)["error"] != "duplicate_instances" {
		t.Fatal("ambiguous target")
	}
}

func TestClockRequestWorker(t *testing.T) {
	l, j := dispatchFixture(t, t.TempDir())
	l.fileChannel = true
	folder := filepath.Join(filepath.Dir(l.directory), "presence")
	id := uuid.NewString()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	stopped := make(chan struct{})
	go func() { defer close(stopped); l.observeForms(ctx) }()
	defer func() { cancel(); <-stopped }()
	next := func(old string) object {
		t.Helper()
		for ctx.Err() == nil {
			p, err := readObject(filepath.Join(folder, "probe.json"), 4096)
			if err == nil && p["clock_id"] != old && p["measure_clock"] == true {
				return p
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatal("no new clock challenge")
		return nil
	}
	reply := func(p object, seq int) {
		t.Helper()
		stamp := clockStamp(time.Now())
		p["instance"], p["seq"], p["state"], p["build"], p["probe"] = id, seq, "idle", "26.D20.U19", p["id"]
		p["capabilities"] = []string{"clock_probe"}
		p["clock"] = object{"id": p["clock_id"], "session": p["session"], "client": stamp, "server": stamp}
		if err := publish(filepath.Join(folder, id+".json"), p); err != nil {
			t.Fatal(err)
		}
	}
	initial := next("")
	reply(initial, 1)
	for {
		l.mutex.Lock()
		ready := l.formsLocked()[id].measurement.id == initial["clock_id"]
		l.mutex.Unlock()
		if ready {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(25 * time.Millisecond)
	}
	result := make(chan object, 1)
	go func() { result <- l.requestClock(ctx) }()
	probe := next(initial["clock_id"].(string))
	select {
	case <-result:
		t.Fatal("cached sample returned")
	default:
	}
	reply(probe, 2)
	if got := <-result; got["success"] != true {
		t.Fatal(got)
	}
	l.mutex.Lock()
	if l.formsLocked()[id].measurement.id != probe["clock_id"] || l.active != nil || l.clockRequest != nil || len(l.slot) != 0 {
		t.Error("wrong sample or changed command state")
	}
	l.mutex.Unlock()
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)
}
