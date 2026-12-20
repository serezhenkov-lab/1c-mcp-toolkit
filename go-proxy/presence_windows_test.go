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
