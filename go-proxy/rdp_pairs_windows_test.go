package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
)

func pairTestHub(t *testing.T) *agentHub {
	t.Helper()
	// Some Windows sandboxes already use 120 bytes for TEMP. Keep the
	// generated exchange roots under the path limit even for subtests.
	root, err := os.MkdirTemp("", "pair-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("LOCALAPPDATA", root)
	if path, e := rdplink.ProfileDir(true); e != nil || filepath.Dir(path) != root {
		t.Fatal("not an isolated PC profile")
	}
	config := filepath.Join(root, "config.json")
	raw := []byte("{\"rdp_dvc\":true}")
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := settings{RDP: true, configPath: config, configDigest: digest(raw)}
	h, err := openAgents(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.close)
	if len(h.routes()) != 0 {
		t.Fatal("expected empty profile")
	}
	return h
}

func pairTestTerminal(t *testing.T) *rdplink.Profile {
	t.Helper()
	local := os.Getenv("LOCALAPPDATA")
	dir := t.TempDir()
	t.Setenv("LOCALAPPDATA", dir)
	if path, e := rdplink.ProfileDir(false); e != nil || filepath.Dir(path) != dir {
		t.Fatal("not an isolated terminal profile")
	}
	terminal, err := rdplink.OpenProfile(false, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOCALAPPDATA", local)
	return terminal
}

func restartPairTestHub(t *testing.T, h *agentHub) *agentHub {
	t.Helper()
	h.close()
	next, err := agentsWithProfile(t.Context(), h.cfg, nil, h.profile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.close)
	return next
}

// No TCP listener or real RDP. Both TLS and the active neighboring 1C form
// use separate net.Pipe streams on the same test hub.
func TestPairStoreLive(t *testing.T) {
	h := pairTestHub(t)
	d := testDVCHub(t)
	h.dvc = d
	m := terminalFixture(t, false, false)
	m.agents.names = []string{"alpha"}
	m.connectAgents(h)
	if m.agentHub != h || len(m.terminalSnapshots("")) != 0 {
		t.Fatal("empty monitor")
	}
	a, b := pairTestTerminal(t), pairTestTerminal(t)
	form := testHello()
	w := taggedDVC(t, d, pluginTag{7})
	gen := boundDVC(t, d, w, form, nil)
	readyDVC(t, d, w, gen)
	route := d.routes[form.Channel]
	done := make(chan object, 1)
	go func() {
		done <- route.invoke(t.Context(), "execute_query", object{"query": "ВЫБРАТЬ 42", "request_id": "neighbor"})
	}()
	request := receiveDVC(t, w, dRequest)
	before := h.routes()
	if err := h.addPair("alpha", a.DER()); err != nil {
		t.Fatal(err)
	}
	first := h.routes()
	if len(before) != 0 || len(first) != 1 || !h.paired("alpha", a.DER()) || h.paired("alpha", b.DER()) {
		t.Fatal("bad initial snapshot")
	}
	if err := a.Trust("pc", base64.StdEncoding.EncodeToString(h.profile.DER()), rdplink.Fingerprint(h.profile.DER())); err != nil {
		t.Fatal(err)
	}
	active := first["alpha"]
	rig := &rdpRig{h: h, pc: h.profile, term: a}
	rig.serve = func(ctx context.Context, c net.Conn, _ *rdplink.Peer) error {
		caps := active.options().Access.Handshake(active.caps, false)
		return rdplink.Serve(ctx, c, caps, func() string { return "online" }, func(context.Context, string, json.RawMessage) (json.RawMessage, error) { return nil, rdplink.ErrDenied })
	}
	sid, stop := rig.connectAs(t, 7, "alpha")
	if active.current(sid, "status") == nil {
		t.Fatal("no TLS session")
	}
	if err := h.addPair("bravo", b.DER()); err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 || h.routes()["alpha"] != active || active.current(sid, "status") == nil {
		t.Fatal("old session lost")
	}
	if rows := m.terminalSnapshots(""); len(rows) != 1 || rows[0]["terminal"] != "alpha" || len(rows[0]["sessions"].([]object)) != 1 {
		t.Fatal("viewer scope changed")
	}
	key := active.peer.Token
	path := "/mcp/rdp?terminal=alpha"
	if code, _ := rig.rpc(path, key, "tools/list", "{}"); code != 200 {
		t.Fatal("MCP entry missing", code)
	}
	if code, _ := rig.rpc("/mcp/rdp?terminal=bravo", key, "tools/list", "{}"); code != 404 {
		t.Fatal("wrong token accepted")
	}
	raw, err := os.ReadFile(h.indexPath())
	if err != nil || bytes.Contains(raw, []byte(key)) || bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(a.DER()))) {
		t.Fatal("copied credentials")
	}
	if err = h.revokePair("alpha"); err != nil {
		t.Fatal(err)
	}
	if active.current(sid, "status") != nil || active.authorized() || len(m.terminalSnapshots("")) != 0 || !h.paired("bravo", b.DER()) {
		t.Fatal("revoked routes")
	}
	if code, _ := rig.rpc(path, key, "tools/list", "{}"); code != 404 {
		t.Fatal("stale token")
	}
	stop()
	resultDVC(t, w, gen, request, "42")
	readyDVC(t, d, w, gen)
	if result := <-done; result["success"] != true || d.routes[form.Channel] != route {
		t.Fatal("neighbor interrupted", result)
	}
	oldToken := h.routes()["bravo"].peer.Token
	h = restartPairTestHub(t, h)
	rig.h = h
	if h.routes()["alpha"] != nil || !h.paired("bravo", b.DER()) || h.routes()["bravo"].peer.Token != oldToken {
		t.Fatal("restart mismatch")
	}
	if code, _ := rig.rpc(path, key, "tools/list", "{}"); code != 404 {
		t.Fatal("token revived")
	}
	if h.addPair("newname", a.DER()) == nil || h.addPair("ALPHA", pairTestTerminal(t).DER()) == nil {
		t.Fatal("revoked identity reused")
	}
}

func TestPairStoreConcurrent(t *testing.T) {
	h := pairTestHub(t)
	a, b := pairTestTerminal(t), pairTestTerminal(t)
	result := make(chan error, 2)
	gate := make(chan struct{})
	var readers sync.WaitGroup
	stop := make(chan struct{})
	readers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, term := range h.routes() {
				_ = term.authorized()
			}
			time.Sleep(time.Millisecond)
		}
	})
	defer func() { close(stop); readers.Wait() }()
	go func() { <-gate; result <- h.addPair("alpha", a.DER()) }()
	go func() { <-gate; result <- h.addPair("ALPHA", b.DER()) }()
	close(gate)
	if e1, e2 := <-result, <-result; (e1 == nil) == (e2 == nil) || len(h.routes()) != 1 {
		t.Fatal("concurrent alias conflict", e1, e2)
	}
	var winner *agentTerminal
	for _, term := range h.routes() {
		winner = term
	}
	der := a.DER()
	if winner.peer.Fingerprint == rdplink.Fingerprint(b.DER()) {
		der = b.DER()
	}
	if h.addPair("same-key", der) == nil || h.addPair("bad/name", der) == nil || h.addPair("broken", []byte("not DER")) == nil {
		t.Fatal("invalid pair")
	}
	if !winner.authorized() || h.pairs.disk.Pending != nil {
		t.Fatal("rollback failed")
	}
	for i := 1; i < 32; i++ {
		if err := h.addPair(fmt.Sprintf("pair-%d", i), pairTestTerminal(t).DER()); err != nil {
			t.Fatal(i, err)
		}
	}
	if h.addPair("overflow", pairTestTerminal(t).DER()) == nil || len(h.routes()) != 32 || !winner.authorized() {
		t.Fatal("bad limit")
	}
	if _, err := h.profile.Peer("overflow"); err == nil {
		t.Fatal("over-limit credential")
	}
}

func TestPairStoreGuard(t *testing.T) {
	h := pairTestHub(t)
	a, b := pairTestTerminal(t), pairTestTerminal(t)
	if err := h.addPair("alpha", a.DER()); err != nil {
		t.Fatal(err)
	}
	term := h.routes()["alpha"]
	input, err := os.ReadFile(h.cfg.configPath)
	if err != nil || digest(input) != h.cfg.configDigest {
		t.Fatal("config changed")
	}
	if os.WriteFile(h.cfg.configPath, append(input, ' '), 0600) != nil {
		t.Fatal("fixture")
	}
	if term.authorized() || h.addPair("blocked", b.DER()) == nil {
		t.Fatal("foreign config accepted")
	}
	if os.WriteFile(h.cfg.configPath, input, 0600) != nil || !term.authorized() {
		t.Fatal("original configuration")
	}
	data, err := os.ReadFile(h.indexPath())
	if err != nil {
		t.Fatal(err)
	}
	if os.WriteFile(h.indexPath(), append(data, ' '), 0600) != nil {
		t.Fatal("fixture")
	}
	if !errors.Is(h.addPair("blocked", b.DER()), errPairStore) || !term.authorized() {
		t.Fatal("stale writer overwrote index")
	}
	if os.WriteFile(h.indexPath(), []byte(strings.Replace(string(data), "\"Version\":1", "\"Version\":2", 1)), 0600) != nil {
		t.Fatal("fixture")
	}
	h.close()
	if bad, err := agentsWithProfile(t.Context(), h.cfg, nil, h.profile); err == nil {
		bad.close()
		t.Fatal("unsupported version")
	}
}

func TestPairStoreInterruptedAdd(t *testing.T) {
	h := pairTestHub(t)
	a := pairTestTerminal(t)
	next := h.pairs.disk
	fp := rdplink.Fingerprint(a.DER())
	next.Pending = &pairRecord{Name: "pending", Fingerprint: fp}
	if err := h.savePairs(next); err != nil {
		t.Fatal(err)
	}
	if err := h.profile.Trust("pending", base64.StdEncoding.EncodeToString(a.DER()), fp); err != nil {
		t.Fatal(err)
	}
	h = restartPairTestHub(t, h)
	if len(h.routes()) != 0 || h.pairs.disk.Pending != nil {
		t.Fatal("uncommitted transaction active")
	}
	if _, err := h.profile.Peer("pending"); err == nil {
		t.Fatal("staged peer not removed")
	}
	if err := h.addPair("pending", a.DER()); err != nil {
		t.Fatal(err)
	}
}

func TestPairStoreRefusedWrite(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			h := pairTestHub(t)
			a, b := pairTestTerminal(t), pairTestTerminal(t)
			if err := h.addPair("alpha", a.DER()); err != nil {
				t.Fatal(err)
			}
			if err := h.addPair("bravo", b.DER()); err != nil {
				t.Fatal(err)
			}
			file, err := windows.UTF16PtrFromString(h.indexPath())
			if err != nil {
				t.Fatal(err)
			}
			handle, err := windows.CreateFile(file, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			func() {
				defer windows.CloseHandle(handle)
				if err := h.addPair("charlie", pairTestTerminal(t).DER()); !errors.Is(err, errPairStore) {
					t.Fatal("write not refused", err)
				}
				if len(h.routes()) != 2 || !h.paired("bravo", b.DER()) {
					t.Fatal("changed on failed add")
				}
				if err := h.revokePair("alpha"); !errors.Is(err, errRevokePending) {
					t.Fatal("false revoke success", err)
				}
				if h.paired("alpha", a.DER()) || !h.paired("bravo", b.DER()) || !slices.Equal(h.pendingRevocations(), []string{"alpha"}) {
					t.Fatal("failed revoke not fenced")
				}
			}()
			if !restart {
				if err := h.revokePair("alpha"); err != nil {
					t.Fatal(err)
				}
			}
			h = restartPairTestHub(t, h)
			if h.routes()["alpha"] != nil || !h.paired("bravo", b.DER()) || len(h.pendingRevocations()) != 0 {
				t.Fatal("stale grant after failure")
			}
		})
	}
}

func TestPairStoreLegacyRevoke(t *testing.T) {
	r := mockRDP(t, nil, nil)
	h := r.h
	old := h.routes()["lab"]
	file := filepath.Join(h.profile.Dir, "peer-lab.json")
	saved, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	owner, id, target, fp := old.peer.PairID(), rdpKey(t), rdpops.Hash("unit-target"), rdpops.Hash("unit-command")
	if _, first, err := h.ledger.Reserve(owner, id, "run_task", target, fp); err != nil || !first {
		t.Fatal("reserve", err)
	}
	if err := h.revokePair("lab"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, saved, 0600); err != nil {
		t.Fatal(err)
	}
	h = restartPairTestHub(t, h)
	if len(h.routes()) != 0 {
		t.Fatal("legacy grant revived")
	}
	op, first, err := h.ledger.Reserve(owner, id, "run_task", target, fp)
	if err != nil || first || op.State != rdpops.Unknown {
		t.Fatal("unknown action replayed", op.State, err)
	}
}
