package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpterminal"
)

// Keep the original profile, operation journal and token through a restart.
// The test profile holds both ends, never touching a user's installation.
func upgradeFixture(t *testing.T, access rdplink.Access) *rdpRig {
	t.Helper()
	r := mockAccess(t, []string{"list"}, []string{"list"}, access, access)
	r.h.close()
	cfg := r.h.cfg
	source := cfg.AgentTerminals["lab"]
	hello := testHello()
	source.Projects = map[string]string{"test": filepath.Join(r.folder, "test-project")}
	source.Probes = map[string]agentProbe{hello.Channel: {Target: strings.Repeat("a", 64), Binding: hello.Binding, Principal: hello.Principal, Database: hello.DB}}
	source.WindowsLogin = true
	source.SecretNames = []string{"test-key"}
	cfg.AgentTerminals["lab"] = source
	cfg.configPath = filepath.Join(r.folder, "config.json")
	raw, err := json.Marshal(cfg.AgentTerminals)
	if err != nil || os.WriteFile(cfg.configPath, raw, 0600) != nil {
		t.Fatal("test configuration")
	}
	cfg.configDigest = digest(raw)
	r.h, err = agentsWithProfile(t.Context(), cfg, nil, r.pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.h.close)
	return r
}

func pairTestBytes(t *testing.T, path string) []byte {
	t.Helper()
	v, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	return v
}

// Perform a real TLS connection over the in-memory stream. Exactly one
// owner has confirmed the new scope.
func assertScopeMismatch(t *testing.T, r *rdpRig) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a, b := net.Pipe()
	defer b.Close()
	done := make(chan struct{})
	go func() { defer close(done); defer a.Close(); splitDVC(ctx, a, pluginTag{4}, r.h.accept) }()
	peer, e := r.term.Peer("pc")
	if e != nil {
		t.Fatal(e)
	}
	conn, e := r.term.ConnectTLS(ctx, b, peer)
	if e != nil {
		t.Fatal("expected TLS identity to match", e)
	}
	if err := r.serve(ctx, conn, peer); err == nil || ctx.Err() != nil {
		t.Fatal("one-sided upgrade did not reject the connection", err)
	}
	<-done
	term := r.h.routes()["lab"]
	if term.has("upload") || len(term.status()["sessions"].([]object)) != 0 {
		t.Fatal("one-sided consent granted access")
	}
}

func confirmTerminalUpgrade(t *testing.T, r *rdpRig) {
	t.Helper()
	r.svc.Close()
	r.svc = nil
	policy := pairTestBytes(t, filepath.Join(r.term.Dir, "policy.json"))
	pcHash := rdplink.Fingerprint(pairTestBytes(t, filepath.Join(r.term.Dir, "peer-pc.json")))
	if e := rdpterminal.ChangeLegacyPolicy(pcHash, rdplink.Fingerprint(policy), rdplink.Fingerprint(r.term.DER()), false); e != nil {
		t.Fatal("terminal consent", e)
	}
	var err error
	r.svc, err = rdpterminal.Open(r.term, &r.paused)
	if err != nil {
		t.Fatal(err)
	}
	r.serve = r.svc.Serve
}

func TestPairUpgradeAndRestart(t *testing.T) {
	for _, access := range []rdplink.Access{{Mode: "observe"}, {Mode: "standard"}, {Mode: "development", Isolated: true}} {
		t.Run(access.Mode, func(t *testing.T) {
			r := upgradeFixture(t, access)
			h := r.h
			old := h.routes()["lab"]
			opt := old.options()
			fp := old.peer.Fingerprint
			owner := old.peer.PairID()
			key := old.peer.Token
			check := func(want error) {
				t.Helper()
				if e := h.upgradePair("lab", fp); !errors.Is(e, want) {
					t.Fatal("upgrade", e, "want", want)
				}
				if want != nil && !old.authorized() {
					t.Fatal("lost original grant")
				}
			}
			if rdpenv.Dev {
				check(rdplink.ErrDenied)
				return
			}
			if h.upgradePair("Lab", fp) == nil || h.upgradePair("lab", rdplink.Fingerprint(r.pc.DER())) == nil {
				t.Fatal("wrong target")
			}
			if err := h.addPair("neighbor", pairTestTerminal(t).DER()); err != nil {
				t.Fatal(err)
			}
			other := h.routes()["neighbor"]
			if len(other.options().Projects) != 0 || len(other.options().Probes) != 0 {
				t.Fatal("new grant inherited unrelated settings")
			}
			sid, stop := r.connect(t, 3)
			check(errPairBusy)
			if old.current(sid, "status") == nil {
				t.Fatal("disturbed existing session")
			}
			stop()
			old.calls.RLock()
			check(errPairBusy)
			old.calls.RUnlock()
			id := rdpKey(t)
			target, request := rdpops.Hash("target"), rdpops.Hash("action")
			if _, fresh, e := h.ledger.Reserve(owner, id, "run_task", target, request); e != nil || !fresh {
				t.Fatal(e)
			}
			check(errPairBusy)
			for _, state := range []rdpops.State{rdpops.Running, rdpops.Waiting, rdpops.Unknown} {
				if _, e := h.ledger.Update(owner, id, state); e != nil {
					t.Fatal(e)
				}
				check(errPairBusy)
			}
			if _, e := h.ledger.Update(owner, id, rdpops.Reviewed); e != nil {
				t.Fatal(e)
			}
			check(nil)
			if old.authorized() || !other.authorized() || h.upgradePair("lab", fp) == nil {
				t.Fatal("stale route or duplicate change")
			}
			verify := func() {
				t.Helper()
				term := h.routes()["lab"]
				if term == nil || !term.authorized() || term.managed == nil || term.peer.Token != key || term.peer.PairID() != owner {
					t.Fatal("identity changed")
				}
				got := term.options()
				if got.ConfirmedPair != owner || got.Mode != "" || got.Isolated || len(got.Allow) != 0 || got.Roots == opt.Roots || !maps.Equal(got.Probes, opt.Probes) || !maps.Equal(got.Projects, opt.Projects) || !slices.Equal(got.SecretNames, opt.SecretNames) || !got.WindowsLogin {
					t.Fatal("unexpected migrated options")
				}
				if digest(pairTestBytes(t, h.cfg.configPath)) != h.cfg.configDigest {
					t.Fatal("configuration changed")
				}
				index := pairTestBytes(t, h.indexPath())
				for _, s := range []string{key, "test-project", "test-key", opt.Roots.Send} {
					if bytes.Contains(index, []byte(s)) {
						t.Fatal("stored a credential or launch setting")
					}
				}
				if op, fresh, e := h.ledger.Reserve(owner, id, "run_task", target, request); e != nil || fresh || op.State != rdpops.Reviewed {
					t.Fatal("lost reviewed operation")
				}
			}
			verify()
			h = restartPairTestHub(t, h)
			r.h = h
			verify()
			assertScopeMismatch(t, r)
			confirmTerminalUpgrade(t, r)
			sid, stop = r.connect(t, 3)
			active := h.routes()["lab"]
			if active.current(sid, "upload") == nil || active.current(sid, "ensure_toolkit") == nil || active.has("open_test_form") {
				t.Fatal("unexpected negotiated methods")
			}
			if response := active.invoke(t.Context(), "workspace_status", rdpInput(object{"session": sid})); response["success"] != true {
				t.Fatal("workspace not available", response)
			}
			stop()
			path := filepath.Join(h.profile.Dir, "peer-lab.json")
			saved := pairTestBytes(t, path)
			if h.revokePair("lab") != nil || h.upgradePair("lab", fp) == nil {
				t.Fatal("revoke")
			}
			if os.WriteFile(path, saved, 0600) != nil {
				t.Fatal("restore stale credential")
			}
			h = restartPairTestHub(t, h)
			if h.routes()["lab"] != nil || h.upgradePair("lab", fp) == nil || h.routes()["neighbor"] == nil {
				t.Fatal("revived grant")
			}
		})
	}
}

func TestPairUpgradeTerminalFirst(t *testing.T) {
	if rdpenv.Dev {
		t.Skip("standard transition only")
	}
	r := upgradeFixture(t, rdplink.Access{Mode: "standard"})
	h := r.h
	old := h.routes()["lab"]
	confirmTerminalUpgrade(t, r)
	assertScopeMismatch(t, r)
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() { <-start; results <- h.upgradePair("lab", old.peer.Fingerprint) }()
	}
	close(start)
	if e1, e2 := <-results, <-results; (e1 == nil) == (e2 == nil) || h.pairs.disk.Generation != 1 {
		t.Fatal("two confirmations must publish only one generation", e1, e2)
	}
	sid, stop := r.connect(t, 7)
	if h.routes()["lab"].current(sid, "upload") == nil {
		t.Fatal("consent missing after transition")
	}
	stop()
	// Consent references one exact alias and token. A similarly named
	// configuration entry or a replacement token must fail on restart.
	h.close()
	reject := func(cfg settings) {
		t.Helper()
		if other, e := agentsWithProfile(t.Context(), cfg, nil, h.profile); e == nil {
			other.close()
			t.Fatal("foreign settings reused the upgraded grant")
		}
	}
	changed := h.cfg
	changed.AgentTerminals = map[string]agentOptions{"Lab": old.options()}
	reject(changed)
	changed.AgentTerminals = nil
	reject(changed)
	path := filepath.Join(h.profile.Dir, "peer-lab.json")
	data := pairTestBytes(t, path)
	replaced := bytes.Replace(data, []byte(old.peer.Token), []byte(strings.Repeat("0", 64)), 1)
	if bytes.Equal(data, replaced) || os.WriteFile(path, replaced, 0600) != nil {
		t.Fatal("token fixture")
	}
	reject(h.cfg)
}

func TestPairUpgradeRetryAfterInstallerRollback(t *testing.T) {
	if rdpenv.Dev {
		t.Skip("standard transition only")
	}
	r := upgradeFixture(t, rdplink.Access{Mode: "observe"})
	h := r.h
	fp := h.routes()["lab"].peer.Fingerprint
	if err := h.upgradePair("lab", fp); err != nil {
		t.Fatal(err)
	}
	index := pairTestBytes(t, h.indexPath())
	policyFile := filepath.Join(r.term.Dir, "policy.json")
	original := pairTestBytes(t, policyFile)
	pcHash := rdplink.Fingerprint(pairTestBytes(t, filepath.Join(r.term.Dir, "peer-pc.json")))
	confirmTerminalUpgrade(t, r)
	r.svc.Close()
	r.svc = nil
	if err := rdpterminal.ChangeLegacyPolicy(pcHash, rdplink.Fingerprint(original), fp, true); err != nil {
		t.Fatal("installer rollback", err)
	}
	if !bytes.Equal(pairTestBytes(t, policyFile), original) {
		t.Fatal("legacy policy was not restored")
	}
	var err error
	r.svc, err = rdpterminal.Open(r.term, &r.paused)
	if err != nil {
		t.Fatal(err)
	}
	r.serve = r.svc.Serve
	r.h = restartPairTestHub(t, h)
	assertScopeMismatch(t, r)
	confirmTerminalUpgrade(t, r)
	sid, stop := r.connect(t, 8)
	if r.h.routes()["lab"].current(sid, "upload") == nil || !bytes.Equal(index, pairTestBytes(t, r.h.indexPath())) {
		t.Fatal("retry required a new PC grant or did not restore access")
	}
	stop()
}

func TestPairUpgradeFailureLeavesOldRights(t *testing.T) {
	if rdpenv.Dev {
		t.Skip("standard transition only")
	}
	r := upgradeFixture(t, rdplink.Access{Mode: "observe"})
	h := r.h
	old := h.routes()["lab"]
	fp := old.peer.Fingerprint
	if e := h.addPair("neighbor", pairTestTerminal(t).DER()); e != nil {
		t.Fatal(e)
	}
	before := pairTestBytes(t, h.indexPath())
	name, e := windows.UTF16PtrFromString(h.indexPath())
	if e != nil {
		t.Fatal(e)
	}
	handle, e := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if e != nil {
		t.Fatal(e)
	}
	func() {
		defer windows.CloseHandle(handle)
		if e := h.upgradePair("lab", fp); !errors.Is(e, errPairStore) {
			t.Fatal("expected failed persistence", e)
		}
	}()
	if !bytes.Equal(before, pairTestBytes(t, h.indexPath())) || !old.authorized() || old.managed != nil {
		t.Fatal("original record changed")
	}
	for _, path := range []string{h.cfg.configPath, filepath.Join(h.profile.Dir, "peer-lab.json")} {
		raw := pairTestBytes(t, path)
		if os.WriteFile(path, []byte("{}"), 0600) != nil || h.upgradePair("lab", fp) == nil || os.WriteFile(path, raw, 0600) != nil {
			t.Fatal("substitution")
		}
	}
	h = restartPairTestHub(t, h)
	if v := h.routes()["lab"]; v == nil || v.managed != nil || v.options().Mode != "observe" {
		t.Fatal("implicit upgrade on restart")
	}
	if err := h.upgradePair("lab", fp); err != nil {
		t.Fatal("retry after failure", err)
	}
}
