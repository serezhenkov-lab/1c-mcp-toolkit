package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpproject"
	"toolkit-proxy/internal/rdpterminal"
)

// One actual proxy-side hub, two mutually authenticated simulated endpoints.
// Identical display names, server/ref and request UUID must not mix logins.
func TestAgentTwoTerminals(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALAPPDATA", dir)
	pc, e := rdplink.OpenProfile(true, true)
	if e != nil {
		t.Fatal(e)
	}
	trust := func(a, b *rdplink.Profile, name string) {
		t.Helper()
		if e := a.Trust(name, base64.StdEncoding.EncodeToString(b.DER()), rdplink.Fingerprint(b.DER())); e != nil {
			t.Fatal(e)
		}
	}
	rights := []string{"list_1c", "start_1c"}
	caps, _ := rdplink.Caps(rights)
	cfg := settings{RDP: true, AgentTerminals: map[string]agentOptions{}}
	runs := map[string]*atomic.Int32{}
	rigs := map[string]*rdpRig{}
	db := rdplaunch.Database{ID: uuid.NewString(), Name: "Проверка", Target: rdplaunch.Target("server", "", "lab", "sample")}
	c := rdplaunch.Catalog{Databases: []rdplaunch.Database{db}, Platforms: []rdplaunch.Platform{{Version: "8.3.27.2342", Client: "1cv8"}}}
	names := []string{"alpha", "bravo"}
	var records []object
	for _, name := range names {
		t.Setenv("LOCALAPPDATA", t.TempDir())
		terminal, e := rdplink.OpenProfile(false, true)
		if e != nil {
			t.Fatal(e)
		}
		trust(pc, terminal, name)
		trust(terminal, pc, "pc")
		records = append(records, object{"name": "Проверка", "id": name, "type": "server", "server": "lab", "ref": "sample", "user": "user-" + name, "password": "synthetic-" + name, "toolkit": object{"mode": "dvc", "terminal": name, "channel": "demo-" + name}})
		cfg.AgentTerminals[name] = agentOptions{Allow: rights, Projects: map[string]string{"fixture": dir}}
		n := new(atomic.Int32)
		runs[name] = n
		rig := &rdpRig{pc: pc, term: terminal}
		rig.serve = func(ctx context.Context, conn net.Conn, _ *rdplink.Peer) error {
			return rdplink.Serve(ctx, conn, caps, func() string { return "online" }, func(_ context.Context, m string, b json.RawMessage) (json.RawMessage, error) {
				if m == "list_1c" {
					return json.Marshal(c)
				}
				if m != "start_1c" {
					return nil, rdplink.ErrDenied
				}
				n.Add(1)
				var a rdpterminal.Action
				if rdplink.Decode(b, &a) != nil || a.Start == nil || a.Start.ID != db.ID || a.Start.Target != db.Target || a.Start.User != "user-"+name || a.Start.Password != "synthetic-"+name {
					t.Error("wrong credentials or target")
					return nil, rdplink.ErrDenied
				}
				return json.Marshal(rdpterminal.Report{Operation: rdpops.Operation{ID: a.ID, Kind: m, State: rdpops.Succeeded}})
			})
		}
		rigs[name] = rig
	}
	t.Setenv("LOCALAPPDATA", dir)
	if os.WriteFile(filepath.Join(dir, ".v8-project.json"), rdpInput(object{"databases": records}), 0600) != nil {
		t.Fatal("fixture")
	}
	h, e := agentsWithProfile(t.Context(), cfg, nil, pc)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(h.close)
	ids := map[string]string{}
	var drop func()
	for i, name := range names {
		rig := rigs[name]
		rig.h = h
		id, stop := rig.connectAs(t, byte(40+i), name)
		ids[name] = id
		if i == 0 {
			drop = stop
		}
	}
	key := rdpKey(t)
	start := func(name, session, db, requestID string) object {
		return h.terminals[name].invoke(t.Context(), "start_1c", rdpInput(object{"project": "fixture", "database": db, "session": session, "request_id": requestID, "mode": "enterprise"}))
	}
	if code, _ := rigs["alpha"].rpc("/mcp/rdp?terminal=bravo", h.terminals["alpha"].peer.Token, "tools/list", "{}"); code != 404 {
		t.Fatal("peer token accepted")
	}
	if start("alpha", ids["bravo"], "alpha", key)["error"] != "stale_or_unavailable_session" {
		t.Fatal("foreign session")
	}
	if start("bravo", ids["bravo"], "alpha", key)["error"] != rdpproject.ErrMismatch.Error() {
		t.Fatal("wrong terminal for project record")
	}
	if start("alpha", ids["alpha"], "Проверка", key)["error"] != rdpproject.ErrChoose.Error() {
		t.Fatal("ambiguous database name")
	}
	for _, name := range names {
		if runs[name].Load() != 0 {
			t.Fatal("unexpected effect")
		}
		if h.terminals[name].taskStatus(t.Context(), key, "")["success"] == true {
			t.Fatal("foreign receipt visible")
		}
		if start(name, ids[name], name, key)["success"] != true {
			t.Fatal("authorized launch denied")
		}
		eventuallyAgent(t, func() bool { return h.terminals[name].taskStatus(t.Context(), key, "")["state"] == "succeeded" })
	}
	drop()
	// A new request for the disconnected endpoint must never fall back to
	// the remaining registration with the same database name and target.
	fresh := rdpKey(t)
	if start("alpha", ids["alpha"], "alpha", fresh)["error"] != "stale_or_unavailable_session" {
		t.Fatal("disconnected session accepted")
	}
	if start("bravo", ids["bravo"], "Проверка", fresh)["error"] != rdpproject.ErrChoose.Error() {
		t.Fatal("disconnect silently resolved the ambiguous name")
	}
	if e := pc.Revoke("alpha"); e != nil {
		t.Fatal(e)
	}
	if start("alpha", ids["alpha"], "alpha", fresh)["error"] != "access_denied" {
		t.Fatal("revoked endpoint accepted")
	}
	for _, name := range names {
		if h.terminals[name].taskStatus(t.Context(), fresh, "")["error"] != "not_found" || runs[name].Load() != 1 {
			t.Fatal("rejected launch created a receipt or ran on another terminal")
		}
	}
	if start("bravo", ids["bravo"], "bravo", key)["state"] != "succeeded" || runs["bravo"].Load() != 1 || runs["alpha"].Load() != 1 {
		t.Fatal("lost other endpoint or duplicate")
	}
}
