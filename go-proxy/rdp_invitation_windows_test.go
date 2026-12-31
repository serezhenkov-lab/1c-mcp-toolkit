package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpterminal"
)

// Use the actual DVC dispatcher. Only the Windows pipe and the two owner
// interfaces are replaced. No TCP listener, external client or 1C database.
func invitationPipe(t *testing.T, h *agentHub, tag byte) (net.Conn, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	pc, term := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer pc.Close()
		h.dvc.serve(context.WithValue(ctx, pluginKey{}, pluginTag{tag}), pc)
	}()
	closeBoth := func() { cancel(); term.Close(); pc.Close(); <-done }
	t.Cleanup(closeBoth)
	return term, closeBoth
}

func invitationFixture(t *testing.T) (*agentHub, *rdplink.Profile) {
	t.Helper()
	h := pairTestHub(t)
	h.dvc = testDVCHub(t)
	h.dvc.agentStream = h.accept
	p, err := rdplink.OpenProfile(false, true)
	if err != nil || filepath.Dir(p.Dir) != filepath.Dir(h.profile.Dir) {
		t.Fatal("temporary terminal", err)
	}
	return h, p
}

func beginInvitation(t *testing.T, h *agentHub, p *rdplink.Profile, tag byte, recovery bool) (*rdplink.Invitation, *rdplink.PairChannel, func()) {
	t.Helper()
	i, err := rdplink.NewInvitation()
	if err != nil {
		t.Fatal(err)
	}
	c, stop := invitationPipe(t, h, tag)
	channel, err := p.OpenPair(t.Context(), c, i, recovery)
	if err != nil {
		t.Fatal("invitation TLS", err)
	}
	return i, channel, stop
}

func invitationID(t *testing.T, h *agentHub, inv *rdplink.Invitation) string {
	t.Helper()
	label, _ := inv.Display()
	id := ""
	eventuallyAgent(t, func() bool {
		for _, row := range h.invites.list() {
			if row["label"] != label {
				continue
			}
			if len(row) != 3 || row["expires_ms"] == nil || row["id"] == nil {
				t.Fatal("unexpected owner preview")
			}
			id = row["id"].(string)
			return true
		}
		return false
	})
	return id
}

func TestInvitationDVCToNormalTLS(t *testing.T) {
	h, p := invitationFixture(t)
	form := testHello()
	wire := taggedDVC(t, h.dvc, pluginTag{9})
	generation := boundDVC(t, h.dvc, wire, form, nil)
	readyDVC(t, h.dvc, wire, generation)
	route := h.dvc.routes[form.Channel]
	check := func(here *rdplink.Profile, want error) {
		t.Helper()
		_, ch, closePair := beginInvitation(t, h, here, 15, true)
		defer closePair()
		if err := ch.CheckSaved("alpha", h.profile.DER()); err != want {
			t.Fatal("recovery", err)
		}
	}
	check(p, rdplink.ErrConflict)
	inv, channel, disconnect := beginInvitation(t, h, p, 9, false)
	id := invitationID(t, h, inv)
	_, code := inv.Display()
	staged := make(chan []byte, 1)
	allow := make(chan struct{})
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	go func() {
		done <- channel.Invite(ctx, inv, func(name string, der []byte) error {
			if name != "alpha" || !bytes.Equal(der, h.profile.DER()) {
				return rdplink.ErrDenied
			}
			staged <- bytes.Clone(der)
			select {
			case <-allow:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	rig := &rdpRig{h: h, pc: h.profile, term: p}
	path := "/mcp/rdp?terminal=alpha"
	assertClosed := func() {
		t.Helper()
		if len(h.routes()) != 0 {
			t.Fatal("published before confirmation")
		}
		if _, err := p.Peer("pc"); err == nil {
			t.Fatal("early terminal trust")
		}
		if _, err := h.profile.Peer("alpha"); err == nil {
			t.Fatal("early PC trust")
		}
		if status, _ := rig.rpc(path, "not-a-key", "tools/list", "{}"); status != 404 {
			t.Fatal("catalog available before pairing")
		}
		if _, err := os.Stat(filepath.Join(p.Dir, "policy.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("policy before consent")
		}
	}
	assertClosed()
	wrong := "000000"
	if wrong == code {
		wrong = "000001"
	}
	if err := h.invites.submit(ctx, id, "alpha", wrong); err != rdplink.ErrCode {
		t.Fatal("wrong code", err)
	}
	assertClosed()
	owner := make(chan error, 1)
	go func() { owner <- h.invites.submit(ctx, id, "alpha", code) }()
	var der []byte
	select {
	case der = <-staged:
	case err := <-owner:
		t.Fatal("premature owner result", err)
	case <-ctx.Done():
		t.Fatal("no prepare")
	}
	assertClosed()
	close(allow)
	if err := <-owner; err != nil {
		t.Fatal("owner", err)
	}
	if err := <-done; err != nil {
		t.Fatal("terminal", err)
	}
	disconnect()
	if len(h.invites.list()) != 0 || !h.paired("alpha", p.DER()) || h.invites.submit(ctx, id, "alpha", code) != rdplink.ErrExpired {
		t.Fatal("invitation replay")
	}
	check(p, nil)
	check(pairTestTerminal(t), rdplink.ErrConflict)
	if err := p.Trust("pc", base64.StdEncoding.EncodeToString(der), rdplink.Fingerprint(der)); err != nil {
		t.Fatal(err)
	}
	pc, err := p.Peer("pc")
	if err != nil {
		t.Fatal(err)
	}
	if err = rdpterminal.InstallConfirmedPolicy(p, pc); err != nil {
		t.Fatal(err)
	}
	rig.svc, err = rdpterminal.Open(p, &rig.paused)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rig.svc.Close)
	rig.serve = rig.svc.Serve
	first, stop := rig.connectAs(t, 9, "alpha")
	alpha := h.routes()["alpha"]
	if alpha.current(first, "list") == nil {
		t.Fatal("missing authenticated link")
	}
	stop()
	second, end := rig.connectAs(t, 9, "alpha")
	if first == second || alpha.current(first, "list") != nil || alpha.current(second, "list") == nil || len(h.invites.list()) != 0 {
		t.Fatal("bad fresh session")
	}
	status, catalog := rig.rpc(path, alpha.peer.Token, "tools/list", "{}")
	if status != 200 || !strings.Contains(catalog, "rdp_list_files") || strings.Contains(catalog, alpha.peer.Token) {
		t.Fatal("authenticated catalog")
	}
	if err := p.Revoke("pc"); err != nil {
		t.Fatal(err)
	}
	if pc.Trusted() || alpha.invoke(t.Context(), "list", rdpInput(object{"session": second, "root": "send"}))["success"] == true {
		t.Fatal("terminal grant survived local revoke")
	}
	testPC, testTerm := net.Pipe()
	defer testPC.Close()
	defer testTerm.Close()
	if _, err := p.ConnectTLS(t.Context(), testTerm, pc); err != rdplink.ErrDenied {
		t.Fatal("reused revoked PC credential")
	}
	end()
	if h.dvc.routes[form.Channel] != route {
		t.Fatal("legacy form replaced")
	}
	result := make(chan object, 1)
	go func() {
		result <- route.invoke(t.Context(), "execute_query", object{"query": "ВЫБРАТЬ 42", "request_id": "legacy"})
	}()
	request := receiveDVC(t, wire, dRequest)
	resultDVC(t, wire, generation, request, "42")
	readyDVC(t, h.dvc, wire, generation)
	if (<-result)["success"] != true {
		t.Fatal("legacy form unavailable")
	}
	if err := h.revokePair("alpha"); err != nil {
		t.Fatal(err)
	}
	check(p, rdplink.ErrConflict)
}

func TestInvitationDVCSlotsAndCancel(t *testing.T) {
	h, p := invitationFixture(t)
	a, _, stopA := beginInvitation(t, h, p, 1, false)
	id := invitationID(t, h, a)
	_, code := a.Display()
	reject := func(tag byte) {
		t.Helper()
		c, stop := invitationPipe(t, h, tag)
		defer stop()
		i, err := rdplink.NewInvitation()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = p.OpenPair(t.Context(), c, i, false); err == nil {
			t.Fatal("extra invitation accepted")
		}
	}
	reject(1)
	b, _, stopB := beginInvitation(t, h, p, 2, false)
	invitationID(t, h, b)
	reject(3)
	if len(h.invites.list()) != 2 {
		t.Fatal("busy invitations displaced")
	}
	stopA()
	if h.invites.submit(t.Context(), id, "alpha", code) != rdplink.ErrExpired {
		t.Fatal("cancel ignored")
	}
	if len(h.invites.list()) != 1 || len(h.routes()) != 0 {
		t.Fatal("cancel changed other session")
	}
	stopB()
	// 2 successes above plus six new streams. Reconnect does not reset
	// the global per-minute start budget.
	for range 6 {
		_, _, stop := beginInvitation(t, h, p, 1, false)
		stop()
	}
	reject(1)
	if len(h.invites.list()) != 0 || len(h.routes()) != 0 {
		t.Fatal("unexpected state after exhaustion")
	}
}

func TestInvitationDVCInterruptedPrepare(t *testing.T) {
	h, p := invitationFixture(t)
	inv, channel, stop := beginInvitation(t, h, p, 3, false)
	id := invitationID(t, h, inv)
	_, code := inv.Display()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	staged := make(chan struct{})
	resume := make(chan struct{})
	agent, owner := make(chan error, 1), make(chan error, 1)
	go func() {
		agent <- channel.Invite(ctx, inv, func(string, []byte) error {
			close(staged)
			select {
			case <-resume:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	go func() { owner <- h.invites.submit(ctx, id, "partial", code) }()
	select {
	case <-staged:
	case err := <-owner:
		t.Fatal("premature reply", err)
	case <-ctx.Done():
		t.Fatal("prepare timeout")
	}
	// The agent staged only public data. The stream disappears before the
	// PC can receive "prepared", so checking this attempt cannot grant access.
	stop()
	close(resume)
	if <-owner == nil || <-agent == nil || len(h.routes()) != 0 {
		t.Fatal("lost stream accepted")
	}
	_, ch, closePair := beginInvitation(t, h, p, 3, true)
	defer closePair()
	if err := ch.CheckSaved("partial", h.profile.DER()); err != rdplink.ErrConflict {
		t.Fatal("orphaned grant", err)
	}
}

func TestInvitationDVCSameAlias(t *testing.T) {
	h, a := invitationFixture(t)
	b := pairTestTerminal(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	type reply struct {
		name      string
		terminal  *rdplink.Profile
		pc, agent error
	}
	out := make(chan reply, 2)
	start := make(chan struct{})
	for index, p := range []*rdplink.Profile{a, b} {
		inv, ch, _ := beginInvitation(t, h, p, byte(index+1), false)
		id := invitationID(t, h, inv)
		_, code := inv.Display()
		name := []string{"same", "SAME"}[index]
		answer := make(chan error, 1)
		go func() { answer <- ch.Invite(ctx, inv, func(string, []byte) error { return nil }) }()
		go func() {
			<-start
			err := h.invites.submit(ctx, id, name, code)
			out <- reply{name, p, err, <-answer}
		}()
	}
	close(start)
	success := 0
	for range 2 {
		select {
		case r := <-out:
			if r.pc == nil && r.agent == nil && h.paired(r.name, r.terminal.DER()) {
				success++
			} else if r.pc != rdplink.ErrConflict || r.agent != rdplink.ErrConflict || h.paired(r.name, r.terminal.DER()) {
				t.Fatal("inconsistent commit", r.pc, r.agent)
			}
		case <-ctx.Done():
			t.Fatal("parallel confirmation timeout")
		}
	}
	if success != 1 || len(h.routes()) != 1 {
		t.Fatal("ambiguous alias")
	}
}
