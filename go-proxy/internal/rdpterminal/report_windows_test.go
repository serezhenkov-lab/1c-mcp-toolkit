package rdpterminal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpreport"
)

func TestReportGuard(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALAPPDATA", dir)
	p, e := rdplink.OpenProfile(false, true)
	if e != nil {
		t.Fatal(e)
	}
	csv := []byte("info,4\nwarn,6\n")
	d := rdpreport.Definition{Descriptor: rdpreport.Descriptor{ID: "check", Action: rdpreport.Action, Version: "1", Result: "csv", Fields: []rdpreport.Field{
		{Name: "type", Role: "level", Type: "enum", Choices: []string{"info"}},
		{Name: "limit", Role: "limit", Type: "integer", Min: 1, Max: 5},
		{Name: "stats", Role: "summary", Type: "boolean"},
	}}, Input: "source.csv", SHA: rdpreport.Sum(csv)}
	c := Policy{Roots: rdplink.Roots{Send: t.TempDir(), Receive: t.TempDir()}, Allow: []string{"run_task", "run_report", "list_tasks"}, Reports: []rdpreport.Definition{d}}
	write := func(cfg Policy) {
		b, e := json.Marshal(cfg)
		if e != nil || os.WriteFile(filepath.Join(p.Dir, "policy.json"), b, 0600) != nil {
			t.Fatal("policy")
		}
	}
	write(c)
	if os.WriteFile(filepath.Join(c.Roots.Receive, d.Input), csv, 0600) != nil {
		t.Fatal("source")
	}
	var paused atomic.Bool
	s, e := Open(p, &paused)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ds, _, e := s.catalog()
	if e != nil {
		t.Fatal(e)
	}
	owner := rdpops.Hash("one")
	for _, tc := range []string{"pause", "remove", "generation", "rights", "occupied", "other_owner", "hardlink"} {
		t.Run(tc, func(t *testing.T) {
			write(c)
			paused.Store(false)
			a := rdpreport.Invocation{ID: nextID(t), Request: rdpreport.Request{Task: d.ID, Version: d.Version, Revision: ds[0].Revision, Values: rdpreport.Values{Level: "info", Limit: 1}}}
			b, _ := json.Marshal(a)
			dst := filepath.Join(c.Roots.Send, "report-"+a.ID+".csv")
			if tc == "occupied" && os.WriteFile(dst, []byte("old"), 0600) != nil {
				t.Fatal("occupied")
			}
			if tc == "hardlink" {
				link := filepath.Join(c.Roots.Receive, "alias.csv")
				if err := os.Link(filepath.Join(c.Roots.Receive, d.Input), link); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(link)
			}
			generation := s.generation.Load()
			change := func() {
				switch tc {
				case "pause":
					paused.Store(true)
				case "remove":
					newer := c
					newer.Reports = nil
					write(newer)
				case "generation":
					s.generation.Add(1)
				case "rights":
					newer := c
					newer.Mode = "observe"
					write(newer)
				}
			}
			// Revoke inside the pre-publication guard after the draft was written.
			changed := false
			raw, e := s.scenario(t.Context(), owner, b, func() bool {
				if _, err := os.Stat(filepath.Join(c.Roots.Send, ".report-"+a.ID+".tmp")); err == nil && !changed {
					changed = true
					change()
				}
				return !paused.Load() && generation == s.generation.Load()
			})
			var r Report
			if e != nil || json.Unmarshal(raw, &r) != nil || r.Scenario == nil {
				t.Fatal("outcome", e)
			}
			out, err := os.ReadFile(dst)
			switch tc {
			case "other_owner":
				if r.Operation.State != rdpops.Succeeded || err != nil {
					t.Fatal(r)
				}
				if _, e := s.log.Get(rdpops.Hash("other"), a.ID); e != rdpops.ErrNotFound {
					t.Fatal("owner")
				}
			case "occupied":
				if string(out) != "old" || r.Operation.State != rdpops.Failed {
					t.Fatal("overwritten")
				}
			case "hardlink":
				if r.Scenario.Runs != 0 || r.Operation.State != rdpops.Rejected || !os.IsNotExist(err) {
					t.Fatal("link")
				}
			default:
				if !changed || !os.IsNotExist(err) || r.Scenario.Reason != "access_changed" || r.Operation.State != rdpops.Failed {
					t.Fatal("guard", r.Scenario, r.Operation)
				}
				if _, e := os.Stat(filepath.Join(c.Roots.Send, ".report-"+a.ID+".tmp")); !os.IsNotExist(e) {
					t.Fatal("draft remains")
				}
			}
		})
	}
}
