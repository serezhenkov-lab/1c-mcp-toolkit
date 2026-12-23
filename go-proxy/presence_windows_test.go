package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPresenceFailedProbeRotation(t *testing.T) {
	l, _ := dispatchFixture(t, t.TempDir())
	dir := l.directory
	folder := filepath.Join(filepath.Dir(dir), "presence")
	probe := filepath.Join(folder, "probe.json")
	id := uuid.NewString()
	path := filepath.Join(folder, id+".json")
	var r presenceReader
	now := time.Now()
	r.scan(dir, l.name, now)
	send := func(seq int, challenge string, elapsed time.Duration) {
		t.Helper()
		if err := publish(path+".ready", object{"version": 1, "channel": l.name,
			"session": filepath.Base(dir), "instance": id, "probe": challenge,
			"seq": seq, "state": "paused", "build": "26.D20.U19"}); err != nil {
			t.Fatal(err)
		}
		r.scan(dir, l.name, now.Add(elapsed))
	}
	send(1, r.probe, 5*time.Second)
	before := r
	held, err := os.Open(probe)
	if err != nil {
		t.Fatal(err)
	}
	r.scanWithClock(dir, l.name, now.Add(probeInterval), true)
	held.Close()
	p, err := readObject(probe, 4096)
	if err != nil || p["id"] != before.probe || before.probe == "" || r.forms[id].Seq != 1 {
		t.Fatal("expected the original probe and signal on a blocked replace", err)
	}
	if r.probe != before.probe || r.clock != before.clock || r.sent != before.sent ||
		r.previousProbe != before.previousProbe || r.previousClock != before.previousClock ||
		r.lastMeasurement != before.lastMeasurement {
		t.Fatal("failed publication advanced probe or clock state")
	}
	r.scanWithClock(dir, l.name, now.Add(11*time.Second), true)
	if r.previousProbe != before.probe || r.previousClock != before.clock ||
		r.probe == before.probe || !r.lastMeasurement.Equal(now.Add(11*time.Second)) {
		t.Fatal("retry lost the published challenge")
	}
	send(2, before.probe, 12*time.Second)
	s, ok := readFormSignal(path)
	if !ok || s.Seq != 2 || r.forms[id].Seq != 2 {
		t.Fatal("late echo lost after retry")
	}
	send(3, r.probe, 13*time.Second)
	send(4, before.probe, 14*time.Second)
	if r.forms[id].Seq != 3 {
		t.Fatal("old echo accepted after current signal")
	}

	// Repeated failures must not extend the absolute lifetime of a probe.
	stale := r.probe
	held, err = os.Open(probe)
	if err != nil {
		t.Fatal(err)
	}
	for second := 21; second <= 26; second++ {
		r.scan(dir, l.name, now.Add(time.Duration(second)*time.Second))
	}
	held.Close()
	send(5, stale, 27*time.Second)
	if r.previousProbe != stale || r.forms[id].Seq != 3 {
		t.Fatal("long lock reopened the grace window")
	}
	send(6, r.probe, 28*time.Second)
	if r.forms[id].Seq != 6 {
		t.Fatal("fresh signal lost after long lock")
	}
}

func TestPresenceReady(t *testing.T) {
	l, _ := dispatchFixture(t, t.TempDir())
	dir := l.directory
	folder := filepath.Join(filepath.Dir(dir), "presence")
	now := time.Now()
	var r presenceReader
	r.scan(dir, l.name, now)
	probe, err := readObject(filepath.Join(folder, "probe.json"), 4096)
	if err != nil || probe["presence_ready"] != true {
		t.Fatal("missing ready negotiation", err)
	}
	id := uuid.NewString()
	path := filepath.Join(folder, id+".json")
	put := func(dest string, seq int, session string) {
		t.Helper()
		if err := publish(dest, object{"version": 1, "channel": l.name, "session": session,
			"instance": id, "seq": seq, "probe": r.probe, "state": "busy", "build": "26.D20.U19"}); err != nil {
			t.Fatal(err)
		}
	}
	session := filepath.Base(dir)
	put(path, 1, session)
	put(path+".tmp", 2, session)
	r.scan(dir, l.name, now)
	check := func(seq uint64) {
		t.Helper()
		s, valid := readFormSignal(path)
		if !valid || s.Seq != seq || r.forms[id].Seq != seq {
			t.Fatalf("want %d, disk %d, memory %d", seq, s.Seq, r.forms[id].Seq)
		}
	}
	check(1)
	if err := os.Rename(path+".tmp", path+".ready"); err != nil {
		t.Fatal(err)
	}
	check(1)
	r.scan(dir, l.name, now)
	check(2)
	for _, bad := range []struct {
		seq     int
		session string
	}{{1, session}, {3, uuid.NewString()}} {
		put(path+".ready", bad.seq, bad.session)
		r.scan(dir, l.name, now)
		check(2)
	}
	if err := os.WriteFile(path+".ready", []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	r.scan(dir, l.name, now)
	check(2)
	// A Windows reader denying delete sharing must leave the previous
	// publication visible. A later sequence can recover without a gap.
	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	put(path+".ready", 3, session)
	r.scan(dir, l.name, now)
	held.Close()
	check(2)
	put(path+".ready", 4, session)
	r.scan(dir, l.name, now)
	check(4)
	for _, file := range []string{path + ".ready", filepath.Join(folder, id+".claimed")} {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatal("pending signal", err)
		}
	}
}

func TestPresenceSignals(t *testing.T) {
	l, j := dispatchFixture(t, t.TempDir())
	dir := l.directory
	root := filepath.Dir(dir)
	folder := filepath.Join(root, "presence")
	now := time.Now()
	var r presenceReader
	r.scan(dir, l.name, now)
	probe, err := readObject(filepath.Join(folder, "probe.json"), 4096)
	if err != nil || probe["id"] != r.probe || !canonical(r.probe) {
		t.Fatal("missing challenge", err)
	}
	first, second := uuid.NewString(), uuid.NewString()
	path := filepath.Join(folder, first+".json")
	signal := func(id string, seq int, state string) object {
		return object{"version": 1, "channel": l.name, "session": filepath.Base(dir), "instance": id, "seq": seq, "probe": r.probe, "state": state, "build": "26.D20.S35", "capabilities": []string{"presence"}}
	}
	write := func(name string, body object) {
		t.Helper()
		if err := publish(name, body); err != nil {
			t.Fatal(err)
		}
	}
	write(path, signal(first, 1, "idle"))
	write(filepath.Join(folder, second+".json"), signal(second, 1, "waiting_executor"))
	r.scan(dir, l.name, now)
	if len(r.forms) != 2 || r.forms[first].State != "idle" || r.forms[second].State != "waiting_executor" {
		t.Fatal(r.forms)
	}
	if !r.forms[first].fresh(now.Add(presenceTTL-time.Nanosecond)) || r.forms[first].fresh(now.Add(presenceTTL)) {
		t.Fatal("incorrect freshness boundary")
	}
	invalidFields := object{
		"seq": 1, "session": uuid.NewString(), "channel": "beta", "version": 2,
		"instance": second, "state": "success", "probe": uuid.NewString(), "build": "invalid",
	}
	for field, value := range invalidFields {
		bad := signal(first, 2, "busy")
		bad[field] = value
		write(path, bad)
		r.scan(dir, l.name, now.Add(time.Second))
		if !r.forms[first].seen.Equal(now) || r.forms[first].Seq != 1 {
			t.Fatalf("accepted invalid %s", field)
		}
	}
	for _, data := range []string{"{", strings.Repeat(" ", 4097) + "{}"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		r.scan(dir, l.name, now.Add(2*time.Second))
		if !r.forms[first].seen.Equal(now) {
			t.Fatal("invalid record refreshed contact")
		}
	}
	write(path, signal(first, 2, "awaiting_approval"))
	r.scan(dir, l.name, now.Add(3*time.Second))
	if r.forms[first].State != "awaiting_approval" {
		t.Fatal("missing approval")
	}
	old := signal(first, 3, "busy")
	off := filepath.Join(root, "offline")
	if err := os.Rename(folder, off); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(folder, []byte("unavailable"), 0600); err != nil {
		t.Fatal(err)
	}
	r.scan(dir, l.name, now.Add(4*time.Second))
	if err := os.Remove(folder); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(off, folder); err != nil {
		t.Fatal(err)
	}
	write(path, old)
	r.scan(dir, l.name, now.Add(5*time.Second))
	if r.forms[first].Seq != 2 || r.probe == old["probe"] {
		t.Fatal("delayed signal refreshed contact")
	}
	write(path, signal(first, 4, "busy"))
	r.scan(dir, l.name, now.Add(6*time.Second))
	if r.forms[first].State != "busy" || r.forms[second].Seq != 1 {
		t.Fatal("recovery failed")
	}
	prior := r.probe
	write(path, signal(first, 5, "awaiting_approval"))
	r.scan(dir, l.name, now.Add(5*time.Second+probeInterval))
	if r.probe == prior || r.forms[first].Seq != 5 {
		t.Fatal("lost the last signal before probe rotation")
	}
	stale := signal(first, 6, "idle")
	stale["probe"] = prior
	write(path, stale)
	r.scan(dir, l.name, now.Add(6*time.Second+probeInterval))
	if r.forms[first].Seq != 5 {
		t.Fatal("old probe accepted after rotation")
	}
	write(path, signal(first, 7, "busy"))
	var restarted presenceReader
	restarted.scan(dir, l.name, now.Add(7*time.Second+probeInterval))
	if len(restarted.forms) != 0 {
		t.Fatal("accepted replay after restart")
	}
	l.presence = r.presenceSnapshot
	l.directory = filepath.Join(root, uuid.NewString())
	if len(l.formsLocked()) != 0 {
		t.Fatal("previous generation visible")
	}
	write(filepath.Join(root, "current.json"), object{"version": 1, "session": filepath.Base(l.directory), "channel": l.name})
	r.scan(l.directory, l.name, now.Add(8*time.Second+probeInterval))
	if len(r.forms) != 0 {
		t.Fatal("old records survived generation change")
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)
}

func TestPresenceTwoLateEchoes(t *testing.T) {
	for _, late := range []bool{true, false} {
		l, _ := dispatchFixture(t, t.TempDir())
		dir := l.directory
		id := uuid.NewString()
		path := filepath.Join(filepath.Dir(dir), "presence", id+".json")
		var r presenceReader
		now := time.Now()
		var echo string
		seq := 0
		for i := 0; i <= 29; i++ {
			at := now.Add(time.Duration(i) * time.Second)
			if i == 6 || i == 9 || i == 19 || i == 28 {
				echo = r.probe
			}
			if i == 7 || i == 13 || i == 23 || i == 29 {
				seq++
				if !late {
					echo = r.probe
				}
				body := object{"version": 1, "channel": l.name, "session": filepath.Base(dir), "instance": id, "seq": seq, "probe": echo, "state": "idle", "build": "26.D20.U19", "capabilities": []string{"presence"}}
				if err := publish(path, body); err != nil {
					t.Fatal(err)
				}
			}
			r.scan(dir, l.name, at)
			if i == 27 || i == 29 {
				f := r.forms[id]
				if !f.fresh(at) || f.Seq != uint64(seq) {
					t.Fatal("lost form during rotation")
				}
			}
		}
	}
}

func TestPresenceLateClock(t *testing.T) {
	l, _ := dispatchFixture(t, t.TempDir())
	dir := l.directory
	var r presenceReader
	start := time.Now().Add(-12 * time.Second)
	r.scan(dir, l.name, start)
	id := uuid.NewString()
	path := filepath.Join(filepath.Dir(dir), "presence", id+".json")
	q := r.clock
	stamp := clockStamp(start.Add(6 * time.Second))
	body := object{
		"version": 1, "channel": l.name, "session": r.session, "instance": id,
		"seq": 1, "state": "idle", "probe": r.probe, "build": "26.D20.U19",
		"capabilities": []string{"clock_probe"},
		"clock":        object{"id": q.id, "session": r.session, "client": stamp, "server": stamp},
	}
	r.scan(dir, l.name, start.Add(probeInterval))
	if err := publish(path, body); err != nil {
		t.Fatal(err)
	}
	r.scan(dir, l.name, time.Now())
	f := r.forms[id]
	if f.measurement.id != q.id || f.measurement.duration < 12*time.Second ||
		f.measurement.client["state"] != "ok" || f.measurement.server["state"] != "ok" {
		t.Fatal("late measurement lost its original timing", f.measurement)
	}
	body["seq"] = 2
	if err := publish(path, body); err != nil {
		t.Fatal(err)
	}
	r.scan(dir, l.name, time.Now())
	if got := r.forms[id]; got.Seq != 1 || got.measurement.received != f.measurement.received {
		t.Fatal("second late signal renewed presence or clock")
	}
}

func TestPresenceGraceLimits(t *testing.T) {
	l, _ := dispatchFixture(t, t.TempDir())
	dir := l.directory
	var r presenceReader
	now := time.Now()
	r.scan(dir, l.name, now)
	old := r.probe
	send := func(id, probe string, seq int, at time.Duration) {
		path := filepath.Join(filepath.Dir(dir), "presence", id+".json")
		body := object{"version": 1, "channel": l.name, "session": r.session, "instance": id, "seq": seq, "state": "idle", "probe": probe, "build": "26.D20.U19"}
		if err := publish(path, body); err != nil {
			t.Fatal(err)
		}
		r.scan(dir, l.name, now.Add(at))
	}
	a, b, c := uuid.NewString(), uuid.NewString(), uuid.NewString()
	r.scan(dir, l.name, now.Add(probeInterval))
	send(a, r.probe, 1, 11*time.Second)
	send(a, old, 2, 12*time.Second)
	if r.forms[a].Seq != 1 {
		t.Fatal("rolled back to old challenge")
	}
	send(b, old, 1, 13*time.Second)
	if r.forms[b].Seq != 1 {
		t.Fatal("lost late response")
	}
	send(b, old, 1, 13500*time.Millisecond)
	if !r.forms[b].seen.Equal(now.Add(13 * time.Second)) {
		t.Fatal("refreshed replay")
	}
	send(c, old, 1, probeInterval+probeGrace)
	if _, ok := r.forms[c]; ok {
		t.Fatal("accepted expired echo")
	}
	// A long pause before rotation must not reopen an expired window.
	old = r.probe
	send(c, old, 2, 26*time.Second)
	if _, ok := r.forms[c]; ok {
		t.Fatal("accepted echo after pause")
	}
}

func TestPresenceBackground(t *testing.T) {
	l, _ := dispatchFixture(t, t.TempDir())
	folder := filepath.Join(filepath.Dir(l.directory), "presence")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.observeForms(ctx) }()
	defer func() { cancel(); <-done }()
	id := uuid.NewString()
	written := false
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
		if !written {
			p, err := readObject(filepath.Join(folder, "probe.json"), 4096)
			if err != nil {
				continue
			}
			p["instance"], p["seq"], p["build"], p["state"], p["probe"] = id, 1, "26.D20.S35", "idle", p["id"]
			if err := publish(filepath.Join(folder, id+".json"), p); err != nil {
				t.Fatal(err)
			}
			written = true
		}
		l.mutex.Lock()
		got := l.formsLocked()[id]
		l.mutex.Unlock()
		if got.fresh(time.Now()) {
			if !l.lastSeen.IsZero() || !l.observed.IsZero() || l.active != nil {
				t.Fatal("registration changed command status")
			}
			return
		}
	}
	t.Fatal("background observation missing")
}
