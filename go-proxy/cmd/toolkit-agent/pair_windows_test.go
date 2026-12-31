package main

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"toolkit-proxy/internal/rdpdesktop"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpterminal"
)

func TestDesktopFirstPairFromCleanProfile(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOCALAPPDATA", root)
	t.Setenv("APPDATA", root)
	for _, side := range []bool{true, false} {
		if dir, err := rdplink.ProfileDir(side); err != nil || filepath.Dir(dir) != root {
			t.Fatal("requires temporary profiles")
		}
	}
	pc, err := rdplink.OpenProfile(true, true)
	if err != nil {
		t.Fatal("isolated PC profile")
	}
	agent, err := rdplink.OpenProfile(false, true)
	if err != nil {
		t.Fatal("isolated terminal profile")
	}

	// Replace only the transport. Ready must issue the invitation and later
	// initiate a regular connection without another event or a restart.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	pipes := make(chan net.Conn)
	d := desktop{profile: agent, pairing: true}
	d.info.Store("")
	d.dial = func(attempt context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		select {
		case pipes <- a:
			return b, nil
		case <-attempt.Done():
			a.Close()
			b.Close()
			return nil, attempt.Err()
		}
	}
	defer func() {
		cancel()
		d.wg.Wait()
		if d.service != nil {
			d.service.Close()
		}
	}()
	next := func(preface string) net.Conn {
		t.Helper()
		select {
		case c := <-pipes:
			deadline, _ := ctx.Deadline()
			c.SetDeadline(deadline)
			buf := make([]byte, len(preface))
			if _, err := io.ReadFull(c, buf); err != nil || string(buf) != preface {
				c.Close()
				t.Fatal("unexpected connection preface")
			}
			return c
		case <-ctx.Done():
			t.Fatal("agent did not initiate connection")
			return nil
		}
	}

	d.event(ctx, rdpdesktop.Ready)
	raw := next(rdplink.PairPreface)
	defer raw.Close()
	invite, err := pc.OpenPair(ctx, raw, nil, false)
	if err != nil || invite.Recovery() || invite.Ping() != nil {
		t.Fatal("fresh invitation unavailable")
	}
	// The PC owner can use only the label and code shown by the agent.
	// Never include the status or the code in test output.
	_, rest, found := strings.Cut(d.status(), "Метка "+invite.Label())
	line, _, _ := strings.Cut(rest, "\n")
	fields := strings.Fields(line)
	if !found || len(fields) != 2 || fields[0] != "Код" || len(fields[1]) != 6 {
		t.Fatal("invitation not shown in tray details")
	}
	if _, err := agent.Peer("pc"); err == nil || hasPending(agent) || d.active.Load() {
		t.Fatal("premature trust")
	}
	err = invite.Confirm(ctx, "lab", fields[1], func(name string, der []byte) error {
		if _, err := agent.Peer("pc"); err == nil {
			return rdplink.ErrDenied
		}
		if name != "lab" || !hasPending(agent) || rdplink.Fingerprint(der) != rdplink.Fingerprint(agent.DER()) {
			return rdplink.ErrDenied
		}
		return pc.Trust(name, base64.StdEncoding.EncodeToString(der), rdplink.Fingerprint(der))
	})
	if err != nil {
		t.Fatal("pair confirmation failed")
	}

	conn := next(rdplink.Preface)
	defer conn.Close()
	other, err := pc.Peer("lab")
	if err != nil {
		t.Fatal("PC did not save the terminal")
	}
	peer, err := agent.Peer("pc")
	if err != nil || peer.PairID() != other.PairID() || hasPending(agent) || d.pairing {
		t.Fatal("agent did not activate the confirmed pair")
	}
	secure, _, err := pc.AcceptTLS(ctx, conn, []*rdplink.Peer{other})
	if err != nil || d.active.Load() {
		t.Fatal("TLS connection must precede access confirmation")
	}
	grant := rdplink.Access{ConfirmedPair: other.PairID()}
	caps, err := grant.Caps(nil)
	if err != nil {
		t.Fatal("standard access unavailable")
	}
	link, err := rdplink.Accept(ctx, secure, grant.Handshake(caps, true))
	if err != nil {
		t.Fatal("first standard handshake failed")
	}
	defer link.Close()
	// Let the terminal finish processing the handshake before checking Ready.
	if _, err := link.Call(ctx, "status", nil, false); err != nil || !d.active.Load() || link.State() != "online" || grant.Negotiated(link) != "standard" ||
		!link.Supports("workspace_status") || !link.Supports("start_1c") || strings.Contains(d.status(), "Код "+fields[1]) {
		t.Fatal("agent did not switch from invitation to standard access")
	}
}

func TestPairTrayWaitsForConsent(t *testing.T) {
	home, err := os.MkdirTemp("", "wait-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("LOCALAPPDATA", home)
	pc, err := rdplink.OpenProfile(true, true)
	if err != nil || filepath.Dir(pc.Dir) != home {
		t.Fatal(err)
	}
	agent, err := rdplink.OpenProfile(false, true)
	if err != nil || filepath.Dir(agent.Dir) != home {
		t.Fatal(err)
	}
	if agent.Trust("pc", base64.StdEncoding.EncodeToString(pc.DER()), rdplink.Fingerprint(pc.DER())) != nil ||
		pc.Trust("test", base64.StdEncoding.EncodeToString(agent.DER()), rdplink.Fingerprint(agent.DER())) != nil {
		t.Fatal("trust")
	}
	peer, err := agent.Peer("pc")
	if err != nil {
		t.Fatal(err)
	}
	other, err := pc.Peer("test")
	if err != nil {
		t.Fatal(err)
	}
	if err = rdpterminal.InstallConfirmedPolicy(agent, peer); err != nil {
		t.Fatal(err)
	}
	d := desktop{profile: agent}
	d.info.Store("")
	d.service, err = rdpterminal.Open(agent, &d.paused)
	if err != nil {
		t.Fatal(err)
	}
	defer d.service.Close()
	for _, confirmed := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		a, b := net.Pipe()
		d.dial = func(context.Context) (net.Conn, error) { return b, nil }
		done := make(chan struct{})
		go func() { defer close(done); d.connect(ctx, peer) }()
		buf := make([]byte, len(rdplink.Preface))
		if _, err = io.ReadFull(a, buf); err != nil || string(buf) != rdplink.Preface {
			cancel()
			a.Close()
			t.Fatal("preface")
		}
		conn, _, err := pc.AcceptTLS(ctx, a, []*rdplink.Peer{other})
		if err != nil || d.active.Load() {
			cancel()
			a.Close()
			t.Fatal("TLS alone must not mark a connection active")
		}
		grant := rdplink.Access{Mode: "observe"}
		if confirmed {
			grant = rdplink.Access{ConfirmedPair: other.PairID()}
		}
		caps, err := grant.Caps(nil)
		if err != nil {
			cancel()
			a.Close()
			t.Fatal(err)
		}
		link, err := rdplink.Accept(ctx, conn, grant.Handshake(caps, true))
		active := d.active.Load()
		a.Close()
		select {
		case <-done:
		case <-ctx.Done():
			cancel()
			t.Fatal("connection did not end")
		}
		cancel()
		if d.active.Load() || active != confirmed {
			t.Fatal("incorrect tray state")
		}
		if !confirmed && (!errors.Is(err, rdplink.ErrDenied) || !strings.Contains(d.status(), "Доступ не подтверждён")) {
			t.Fatal("consent mismatch not shown", err)
		}
		if confirmed && (err != nil || link == nil) {
			t.Fatal("no confirmed session", err)
		}
	}
}

func TestPendingPairActivation(t *testing.T) {
	root, err := os.MkdirTemp("", "t119-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	t.Setenv("LOCALAPPDATA", root)
	p, e := rdplink.OpenProfile(false, true)
	if e != nil || filepath.Dir(p.Dir) != root {
		t.Fatal(e)
	}
	pc, e := rdplink.OpenProfile(true, true)
	if e != nil {
		t.Fatal(e)
	}
	d := desktop{profile: p, pairing: true}
	d.info.Store("test")
	if d.stagePair(t.Context(), "sample", pc.DER()) != nil || !hasPending(p) {
		t.Fatal("stage")
	}
	if _, err := p.Peer("pc"); err == nil {
		t.Fatal("premature trust")
	}
	// Recovery cannot begin a new PAKE or select a different PC.
	otherRoot := t.TempDir()
	t.Setenv("LOCALAPPDATA", otherRoot)
	other, e := rdplink.OpenProfile(true, true)
	if e != nil {
		t.Fatal(e)
	}
	t.Setenv("LOCALAPPDATA", root)
	verify := func(active *rdplink.Profile, ok bool) error {
		a, b := net.Pipe()
		defer b.Close()
		d.dial = func(context.Context) (net.Conn, error) { return b, nil }
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		end := make(chan struct{})
		go func() {
			defer close(end)
			defer a.Close()
			buf := make([]byte, len(rdplink.PairPreface))
			if n, e := a.Read(buf); e != nil || n != len(buf) || string(buf) != rdplink.PairPreface {
				return
			}
			q, e := active.OpenPair(ctx, a, nil, false)
			if e == nil {
				q.AnswerSaved(func(name string, der []byte) bool {
					return ok && name == "sample" && rdplink.Fingerprint(p.DER()) == rdplink.Fingerprint(der)
				})
			}
		}()
		err := d.exchange(ctx, true)
		<-end
		return err
	}
	if verify(other, true) == nil || verify(pc, false) == nil || verify(pc, true) != nil {
		t.Fatal("wrong recovery")
	}
	if e = d.activatePair(t.Context()); e != nil {
		t.Fatal(e)
	}
	defer d.service.Close()
	if d.pairing || hasPending(p) {
		t.Fatal("still pending")
	}
	if _, err := p.Peer("pc"); err != nil {
		t.Fatal(err)
	}
	if d.exchange(t.Context(), false) != rdplink.ErrConflict {
		t.Fatal("cannot replace live pair")
	}
	d.event(t.Context(), rdpdesktop.Revoke)
	if _, e = p.Peer("pc"); e == nil || !strings.Contains(d.status(), "отозвано") {
		t.Fatal("revoke")
	}
	if _, e = os.Lstat(filepath.Join(p.Dir, "policy.json")); !os.IsNotExist(e) {
		t.Fatal("old policy transferred")
	}
	if d.stagePair(t.Context(), "sample", pc.DER()) == nil {
		t.Fatal("revoked")
	}
}
