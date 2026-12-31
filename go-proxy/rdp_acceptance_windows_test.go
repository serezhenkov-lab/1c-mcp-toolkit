package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpterminal"
)

// TASK-125, 9.4. Two separate net.Pipe streams represent the agent and a
// bound S18 form in the same mstsc connection. Keep the form's first request
// in flight through revocation and the replacement pair's first reconnect.
func TestAgentAcceptanceNeighbor(t *testing.T) {
	rig, _, _ := confirmedRig(t)
	h := testDVCHub(t)
	rig.h.dvc = h
	h.agentStream = rig.h.accept
	const tag = 125
	sid, disconnect := rig.connect(t, tag)
	defer disconnect()
	term := rig.h.routes()["lab"]
	agent := term.current(sid, "status")
	if agent == nil {
		t.Fatal("no agent connection")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	workspace := func() bool {
		return term.invoke(ctx, "workspace_status", rdpInput(object{"session": sid}))["success"] == true
	}
	if !workspace() {
		t.Fatal("agent not available before pause")
	}

	form := testHello()
	wire := taggedDVC(t, h, pluginTag{tag})
	gen := boundDVC(t, h, wire, form, nil)
	readyDVC(t, h, wire, gen)
	route := h.routes[form.Channel]
	const id = "neighbor-125"
	const query = "ВЫБРАТЬ 42 КАК Ответ"
	read := func() object {
		return route.invokeOn(ctx, "execute_query", object{"request_id": id, "query": query}, gen)
	}
	done := make(chan object, 1)
	go func() { done <- read() }()
	request := receiveDVC(t, wire, dRequest)
	op, _ := request["operation_id"].(string)
	if op == "" || request["origin"] != gen || !strings.Contains(string(rdpInput(request)), query) {
		t.Fatal("unexpected form command")
	}
	// A second REQUEST or a changed generation also fails this wire check.
	ping := func() {
		t.Helper()
		nonce := uuid.NewString()
		sendDVC(t, wire, dPing, object{"generation": gen, "nonce": nonce})
		if receiveDVC(t, wire, dPong)["nonce"] != nonce {
			t.Fatal("form stopped responding")
		}
	}
	pending := func() {
		t.Helper()
		if read()["error"] != "operation_pending" {
			t.Fatal("pending request lost or reissued")
		}
		ping()
	}
	for _, state := range []string{"paused", "online"} {
		rig.paused.Store(state == "paused")
		if _, err := agent.link.Call(ctx, "status", nil, false); err != nil || agent.link.State() != state {
			t.Fatal("agent state", state, err)
		}
		if workspace() != (state == "online") {
			t.Fatal("agent permissions did not track pause")
		}
		pending()
	}

	if err := rig.h.revokePair("lab"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-agent.link.Done():
	case <-ctx.Done():
		t.Fatal("revoked connection still open")
	}
	if term.authorized() || workspace() || rig.h.addPair("newname", rig.term.DER()) == nil {
		t.Fatal("old agent identity accepted after revocation")
	}
	pending()

	const alias = "replacement"
	next := pairNeighborReplacement(t, ctx, rig.h, tag, alias)
	if h.routes[form.Channel] != route || workspace() {
		t.Fatal("pairing replaced the form or restored the revoked session")
	}
	pending()
	fresh := rig.h.routes()[alias]
	first, stop := next.connectAs(t, tag, alias)
	check := func(session string) {
		t.Helper()
		if session == sid || fresh.invoke(ctx, "workspace_status", rdpInput(object{"session": session}))["success"] != true {
			t.Fatal("replacement agent not available")
		}
		pending()
	}
	check(first)
	stop()
	second, closeNext := next.connectAs(t, tag, alias)
	defer closeNext()
	if second == first || fresh.current(first, "status") != nil {
		t.Fatal("replacement reused a disconnected session")
	}
	if code, _ := next.rpc("/mcp/rdp?terminal="+alias, term.peer.Token, "tools/list", "{}"); code != 404 {
		t.Fatal("replacement accepted revoked token")
	}
	check(second)

	receipt := resultDVC(t, wire, gen, request, "42")
	readyDVC(t, h, wire, gen)
	select {
	case out := <-done:
		if out["success"] != true || !strings.Contains(string(rdpInput(out)), `"Ответ":"42"`) {
			t.Fatal("original result lost")
		}
	case <-ctx.Done():
		t.Fatal("no answer from form")
	}
	if replay := read(); replay["success"] != true || !strings.Contains(string(rdpInput(replay)), `"Ответ":"42"`) {
		t.Fatal("result not replayed")
	}
	ping()
	snapshot := route.invoke(ctx, "get_operation_by_request_id", object{"request_id": id})
	if snapshot["operation_id"] != op || snapshot["status"] != "succeeded" {
		t.Fatal("original operation not preserved")
	}
	var deliveries, operations int
	var digest string
	err := h.j.db.QueryRowContext(ctx, "SELECT count(*), (SELECT count(*) FROM operations), max(digest) FROM dvc_delivery").Scan(&deliveries, &operations, &digest)
	if err != nil || deliveries != 1 || operations != 1 || digest != receipt["digest"] {
		t.Fatal("expected one operation, one delivery and its original receipt", err)
	}
}

// Only the two owner interfaces are simulated. The new terminal has an
// independent profile and needs its own invitation and confirmed policy.
func pairNeighborReplacement(t *testing.T, ctx context.Context, h *agentHub, tag byte, alias string) *rdpRig {
	t.Helper()
	p := pairTestTerminal(t)
	inv, channel, stop := beginInvitation(t, h, p, tag, false)
	defer stop()
	id := invitationID(t, h, inv)
	_, code := inv.Display()
	accepted := make(chan error, 1)
	go func() {
		accepted <- channel.Invite(ctx, inv, func(name string, der []byte) error {
			if name != alias || !bytes.Equal(der, h.profile.DER()) {
				return rdplink.ErrDenied
			}
			return nil
		})
	}()
	if err := h.invites.submit(ctx, id, alias, code); err != nil {
		t.Fatal("PC confirmation", err)
	}
	if err := <-accepted; err != nil || !h.paired(alias, p.DER()) {
		t.Fatal("terminal confirmation", err)
	}
	return openInvitedTerminal(t, h, p)
}

func openInvitedTerminal(t *testing.T, h *agentHub, p *rdplink.Profile) *rdpRig {
	t.Helper()
	der := h.profile.DER()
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
	r := &rdpRig{h: h, pc: h.profile, term: p}
	r.svc, err = rdpterminal.Open(p, &r.paused)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.svc.Close)
	r.serve = r.svc.Serve
	return r
}
