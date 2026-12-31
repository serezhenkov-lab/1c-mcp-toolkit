package rdpterminal

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpreport"
)

type upgradeStand struct {
	profile                    *rdplink.Profile
	peer                       *rdplink.Peer
	terminal, pc, policy, path string
}

func localUpgrade(t *testing.T, policy []byte) upgradeStand {
	t.Helper()
	home, err := os.MkdirTemp("", "up-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("LOCALAPPDATA", home)
	terminal, err := rdplink.OpenProfile(false, true)
	if err != nil || filepath.Dir(terminal.Dir) != home {
		t.Fatal("terminal profile", err)
	}
	pc, err := rdplink.OpenProfile(true, true)
	if err != nil || filepath.Dir(pc.Dir) != home {
		t.Fatal("pc profile", err)
	}
	if err = terminal.Trust("pc", base64.StdEncoding.EncodeToString(pc.DER()), rdplink.Fingerprint(pc.DER())); err != nil {
		t.Fatal(err)
	}
	peer, err := terminal.Peer("pc")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(terminal.Dir, "peer-pc.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := upgradeStand{profile: terminal, peer: peer, pc: rdplink.Fingerprint(raw), terminal: rdplink.Fingerprint(terminal.DER()), policy: "absent", path: filepath.Join(terminal.Dir, "policy.json")}
	if policy != nil {
		if err = os.WriteFile(s.path, policy, 0600); err != nil {
			t.Fatal(err)
		}
		s.policy = rdplink.Fingerprint(policy)
	}
	return s
}

func (s upgradeStand) change(rollback bool) error {
	return ChangeLegacyPolicy(s.pc, s.policy, s.terminal, rollback)
}

func TestLegacyUpgradeRoundTrip(t *testing.T) {
	catalog := []rdpreport.Definition{{Descriptor: rdpreport.Descriptor{ID: "example", Action: rdpreport.Action, Version: "1", Result: "csv", Fields: []rdpreport.Field{
		{Name: "level", Role: "level", Type: "enum", Choices: []string{"info"}},
		{Name: "limit", Role: "limit", Type: "integer", Min: 1, Max: 9},
		{Name: "stats", Role: "summary", Type: "boolean"},
	}}, Input: "source.csv", SHA: rdpreport.Sum([]byte("info,1\n"))}}
	for _, mode := range []string{"absent", "observe", "standard", "development"} {
		t.Run(mode, func(t *testing.T) {
			var original []byte
			if mode != "absent" {
				cfg := Policy{Access: rdplink.Access{Mode: mode, Isolated: mode == "development"}, Allow: []string{"list_1c"}, Reports: catalog}
				cfg.Launch.TestOnly = true
				b, err := json.MarshalIndent(cfg, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				original = append([]byte("\xef\xbb\xbf"), b...)
			}
			s := localUpgrade(t, original)
			if rdpenv.Dev {
				if s.change(false) == nil || s.change(true) == nil {
					t.Fatal("Dev accepted a Standard migration")
				}
				return
			}
			db, err := rdpops.Open(s.profile.Dir)
			if err != nil {
				t.Fatal(err)
			}
			id, owner := nextID(t), s.peer.PairID()
			if _, fresh, e := db.Reserve(owner, id, "start_1c", rdpops.Hash("target"), rdpops.Hash("launch")); e != nil || !fresh {
				db.Close()
				t.Fatal(e)
			}
			receipt, err := db.Update(owner, id, rdpops.Succeeded)
			db.Close()
			if err != nil {
				t.Fatal(err)
			}
			if err = s.change(false); err != nil {
				t.Fatal("upgrade", err)
			}
			if s.change(false) == nil {
				t.Fatal("stale authorization")
			}
			service, err := Open(s.profile, &atomic.Bool{})
			if err != nil {
				t.Fatal("reopen", err)
			}
			defer func() {
				if service != nil {
					service.Close()
				}
			}()
			got := service.initial
			if got.ConfirmedPair != owner || got.Launch.TestOnly || got.Mode != "" || len(got.Allow) != 0 || got.Roots.Receive == "" || !s.peer.Trusted() {
				t.Fatal("wrong active policy")
			}
			if mode != "absent" {
				if !reflect.DeepEqual(got.Reports, catalog) {
					t.Fatal("report definition changed")
				}
				if list, _, err := service.catalog(); err != nil || len(list) != 1 {
					t.Fatal("catalog", err)
				}
			}
			if after, err := service.log.Get(owner, id); err != nil || after != receipt {
				t.Fatal("receipt changed", err)
			}
			if !errors.Is(s.change(true), rdpops.ErrBusy) {
				t.Fatal("rollback while active")
			}
			service.Close()
			service = nil
			if err = s.change(true); err != nil {
				t.Fatal("rollback", err)
			}
			restored, err := os.ReadFile(s.path)
			if mode == "absent" && !os.IsNotExist(err) || mode != "absent" && (err != nil || !bytes.Equal(original, restored)) {
				t.Fatal("prior policy not restored")
			}
			if err = s.change(false); err != nil {
				t.Fatal("retry", err)
			}
			if err = s.profile.Revoke("pc"); err != nil {
				t.Fatal(err)
			}
			if s.change(true) == nil || s.change(false) == nil || s.peer.Trusted() {
				t.Fatal("revocation reversed")
			}
		})
	}
}

func TestLegacyUpgradeRejectsStaleConsent(t *testing.T) {
	if rdpenv.Dev {
		t.Skip("Standard only")
	}
	data := []byte(`{"access_mode":"observe"}`)
	s := localUpgrade(t, data)
	wrong := rdplink.Fingerprint([]byte("other pair"))
	for _, input := range [][3]string{{wrong, s.policy, s.terminal}, {s.pc, wrong, s.terminal}, {s.pc, s.policy, wrong}, {s.pc, "absent", s.terminal}} {
		if ChangeLegacyPolicy(input[0], input[1], input[2], false) == nil {
			t.Fatal("stale wizard accepted")
		}
	}
	pending := filepath.Join(s.profile.Dir, "pending-pair.json")
	if os.WriteFile(pending, []byte("{}"), 0600) != nil || s.change(false) == nil || os.Remove(pending) != nil {
		t.Fatal("pending pair")
	}
	lock, err := os.Open(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if s.change(false) == nil {
		lock.Close()
		t.Fatal("replaced a locked policy")
	}
	lock.Close()
	if actual, err := os.ReadFile(s.path); err != nil || !bytes.Equal(actual, data) {
		t.Fatal("prior policy lost")
	}
	if err = s.change(false); err != nil {
		t.Fatal("retry after lock", err)
	}
	changed, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	changed = append(changed, '\n')
	if os.WriteFile(s.path, changed, 0600) != nil || s.change(true) == nil {
		t.Fatal("rollback ignored a subsequent edit")
	}
	if actual, err := os.ReadFile(s.path); err != nil || !bytes.Equal(actual, changed) {
		t.Fatal("lost subsequent edit")
	}
}

func TestLegacyUpgradeBadInput(t *testing.T) {
	if rdpenv.Dev {
		t.Skip("Standard only")
	}
	for _, data := range []string{"null", `{"unknown_field":true}`, `{"reports":[{"task":"old"}]}`, `{"confirmed_pair_v1":"unrelated"}`} {
		s := localUpgrade(t, []byte(data))
		if s.change(false) == nil {
			t.Fatal("invalid legacy policy was accepted")
		}
		if actual, err := os.ReadFile(s.path); err != nil || string(actual) != data {
			t.Fatal("original policy changed")
		}
	}
	s := localUpgrade(t, nil)
	if err := s.change(false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.profile.Dir, "legacy-"+rdpops.Hash(s.peer.PairID(), s.pc, s.policy)+".bak")
	if err := os.WriteFile(path, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if s.change(true) == nil {
		t.Fatal("restored a changed backup")
	}
	var cfg Policy
	if err := s.profile.LoadPolicy(&cfg); err != nil || cfg.ConfirmedPair != s.peer.PairID() {
		t.Fatal("lost confirmed grant")
	}
}

func TestLegacyUpgradeOutstanding(t *testing.T) {
	if rdpenv.Dev {
		t.Skip("Standard only")
	}
	for _, state := range []rdpops.State{rdpops.Starting, rdpops.Running, rdpops.Waiting, rdpops.Unknown} {
		t.Run(string(state), func(t *testing.T) {
			s := localUpgrade(t, nil)
			db, err := rdpops.Open(s.profile.Dir)
			if err != nil {
				t.Fatal(err)
			}
			id, owner := nextID(t), s.peer.PairID()
			_, _, err = db.Reserve(owner, id, "start_1c", rdpops.Hash("target"), rdpops.Hash("launch"))
			if err == nil && state != rdpops.Starting {
				_, err = db.Update(owner, id, state)
			}
			db.Close()
			if err != nil {
				t.Fatal(err)
			}
			journal := filepath.Join(s.profile.Dir, "operations.db")
			before, err := os.ReadFile(journal)
			if err != nil {
				t.Fatal(err)
			}
			if !errors.Is(s.change(false), rdpops.ErrBusy) {
				t.Fatal("outstanding operation ignored")
			}
			if after, err := os.ReadFile(journal); err != nil || !bytes.Equal(before, after) {
				t.Fatal("journal modified")
			}
			if _, err = os.Lstat(s.path); !os.IsNotExist(err) {
				t.Fatal("unexpected policy")
			}
		})
	}
}
