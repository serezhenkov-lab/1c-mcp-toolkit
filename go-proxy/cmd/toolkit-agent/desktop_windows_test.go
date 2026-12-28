package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"toolkit-proxy/internal/rdpdesktop"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpterminal"
)

func TestSessionLifecycle(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALAPPDATA", dir)
	if p, e := rdplink.ProfileDir(false); e != nil || filepath.Dir(p) != dir {
		t.Fatal("requires temporary profile")
	}
	pc, e := rdplink.OpenProfile(true, true)
	if e != nil {
		t.Fatal(e)
	}
	terminal, e := rdplink.OpenProfile(false, true)
	if e != nil {
		t.Fatal(e)
	}
	if e = terminal.Trust("pc", base64.StdEncoding.EncodeToString(pc.DER()), rdplink.Fingerprint(pc.DER())); e != nil {
		t.Fatal(e)
	}
	opened := make(chan struct{}, 2)
	closed := make(chan struct{}, 2)
	d := desktop{profile: terminal, dial: func(ctx context.Context) (net.Conn, error) {
		opened <- struct{}{}
		<-ctx.Done()
		closed <- struct{}{}
		return nil, ctx.Err()
	}}
	d.info.Store("ready")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	wait := func(ch chan struct{}) {
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal("timeout")
		}
	}
	d.event(ctx, rdpdesktop.Ready)
	if d.service == nil {
		t.Fatal("initialization")
	}
	defer d.service.Close()
	wait(opened)
	d.event(ctx, rdpdesktop.Pause)
	if !strings.Contains(d.status(), "паузе") {
		t.Fatal("pause")
	}
	d.event(ctx, rdpdesktop.Resume)
	if d.paused.Load() {
		t.Fatal("resume")
	}
	d.event(ctx, rdpdesktop.Disconnected)
	wait(closed)
	d.event(ctx, rdpdesktop.Reconnected)
	wait(opened)
	d.event(ctx, rdpdesktop.Revoke)
	wait(closed)
	d.event(ctx, rdpdesktop.Reconnected)
	d.event(ctx, rdpdesktop.Resume)
	d.event(ctx, rdpdesktop.Exit)
	d.wg.Wait()
	if !d.paused.Load() || len(opened) != 0 {
		t.Fatal("reconnected after revoke")
	}
	if _, err := terminal.Peer("pc"); err == nil {
		t.Fatal("still trusted")
	}
	if n, e := rdpops.Unresolved(terminal.Dir); e != nil || n != 0 {
		t.Fatal(n, e)
	}
}

func TestReviewCurrentPair(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALAPPDATA", dir)
	for _, pc := range []bool{false, true} {
		if p, e := rdplink.ProfileDir(pc); e != nil || filepath.Dir(p) != dir {
			t.Fatal("requires temporary profiles")
		}
	}
	pc, e := rdplink.OpenProfile(true, true)
	if e != nil {
		t.Fatal(e)
	}
	terminal, e := rdplink.OpenProfile(false, true)
	if e != nil {
		t.Fatal(e)
	}
	if e = terminal.Trust("pc", base64.StdEncoding.EncodeToString(pc.DER()), rdplink.Fingerprint(pc.DER())); e != nil {
		t.Fatal(e)
	}
	p, e := terminal.Peer("pc")
	if e != nil {
		t.Fatal(e)
	}
	owner, other := p.PairID(), rdpops.Hash("other")
	d := desktop{profile: terminal}
	d.service, e = rdpterminal.Open(terminal, &d.paused)
	if e != nil {
		t.Fatal(e)
	}
	defer d.service.Close()
	// Seed only the isolated test DB. Reopening a ledger would initiate crash recovery.
	db, e := sql.Open("sqlite", filepath.Join(terminal.Dir, "operations.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	add := func(pair, kind string, state rdpops.State) string {
		t.Helper()
		u, e := uuid.NewV7()
		if e != nil {
			t.Fatal(e)
		}
		id := u.String()
		if _, e := db.Exec("INSERT INTO operations(owner,id,kind,target,fingerprint,state,updated) VALUES(?,?,?,?,?,?,?)", pair, id, kind, rdpops.Hash(id), rdpops.Hash(id, kind), state, time.Now().UnixMilli()); e != nil {
			t.Fatal(e)
		}
		return id
	}
	first := add(owner, "start_1c", rdpops.Unknown)
	second := add(owner, "run_task", rdpops.Unknown)
	changed := add(owner, "ensure_toolkit", rdpops.Unknown)
	running := add(owner, "run_task", rdpops.Running)
	waiting := add(owner, "start_1c", rdpops.Waiting)
	foreign := add(other, "run_task", rdpops.Unknown)
	rows, e := d.reviews()
	if e != nil || len(rows) != 3 {
		t.Fatalf("expected 3 unknowns, got %d (%v)", len(rows), e)
	}
	choices := map[string]rdpdesktop.ReviewChoice{}
	for _, row := range rows {
		choices[row.ID] = row
	}
	if choices[first].Kind != "start_1c" || choices[second].Kind != "run_task" || choices[changed].Kind != "ensure_toolkit" {
		t.Fatal("wrong review scope")
	}
	if _, e := db.Exec("UPDATE operations SET state='running' WHERE owner=? AND id=?", owner, changed); e != nil {
		t.Fatal(e)
	}
	if choices[changed].Confirm() == nil {
		t.Fatal("stale confirmation")
	}
	if e := choices[second].Confirm(); e != nil {
		t.Fatal(e)
	}
	if choices[second].Confirm() == nil {
		t.Fatal("duplicate confirmation")
	}
	if e := terminal.Revoke("pc"); e != nil {
		t.Fatal(e)
	}
	if choices[first].Confirm() == nil {
		t.Fatal("confirmed after revocation")
	}
	for id, want := range map[string]rdpops.State{first: rdpops.Unknown, second: rdpops.Reviewed, changed: rdpops.Running, running: rdpops.Running, waiting: rdpops.Waiting, foreign: rdpops.Unknown} {
		pair := owner
		if id == foreign {
			pair = other
		}
		var got rdpops.State
		if e := db.QueryRow("SELECT state FROM operations WHERE owner=? AND id=?", pair, id).Scan(&got); e != nil || got != want {
			t.Fatal(id, got, e)
		}
	}
}
