package main

import (
	"database/sql/driver"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"modernc.org/sqlite"
)

func reserveCandidate(t *testing.T, h *dvcHub, fresh dvcHello) dvcHello {
	t.Helper()
	fresh.Proof = challengeFor(t, h, fresh, rebindPeer)
	if !dvcUUID(fresh.Proof) {
		t.Fatal("no proof")
	}
	token := manageCandidate(t, h.monitor, "rebind", fresh.Channel, "", 200)
	manageCandidate(t, h.monitor, "rebind", fresh.Channel, token, 200)
	fresh.Attempt = uuid.NewString()
	return fresh
}

func TestRebindStandaloneDVC(t *testing.T) {
	h := testDVCHub(t)
	m := testDVCMonitor(t, false, nil)
	m.management = true
	h.connectMonitor(m)
	old, next := testHello(), testHello()
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, old, nil)
	readyDVC(t, h, w, gen)
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
	first := h.routes[old.Channel]
	next.Caps = append(next.Caps, rebindCap)
	next.DB = "v2:bsp:" + strings.Repeat("b", 64) + ":" + old.DB
	next = reserveCandidate(t, h, next)
	w = rebindWire(t, h, rebindPeer)
	gen = boundDVC(t, h, w, next, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[old.Channel]
	if !first.revoked.Load() || r == first || r.token == first.token || r.status()["can_dispatch"] != true {
		t.Fatal("standalone dispatch or revocation")
	}
}

func TestRebindReplacement(t *testing.T) {
	for _, file := range []bool{false, true} {
		root := t.TempDir()
		var old, fresh dvcHello
		var revoked string
		t.Run(fmt.Sprint("replace-file-", file), func(t *testing.T) {
			h, b, c := rebindStand(t, root, file)
			old, fresh = b, c
			reg := h.registry
			oldRoute := h.routes[old.Channel]
			entry := callEvent{ID: uuid.NewString(), Channel: b.Channel, Tool: "get_metadata", Stage: "started", At: time.Now()}
			if err := h.monitor.history.write([]callEvent{entry}); err != nil {
				t.Fatal(err)
			}
			var session string
			if oldRoute != nil {
				revoked = oldRoute.token
			}
			sibling := testHello()
			sibling.Channel = "alternative"
			sibling.DB = fresh.DB
			next := localDVC(t, h)
			siblingGen := boundDVC(t, h, next, sibling, nil)
			readyDVC(t, h, next, siblingGen)
			sib := h.routes[sibling.Channel]
			confirmed := reserveCandidate(t, h, fresh)
			if file {
				deadline := time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					if reg.j.db.QueryRow("SELECT session FROM file_channel WHERE channel=?", b.Channel).Scan(&session) == nil && session != "" {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if session == "" {
					t.Fatal("missing initial file session")
				}
			}
			if _, why := reg.bind(old.Channel, old.DB, old.Instance, uuid.NewString(), file, time.Now()); why == "" {
				t.Fatal("local entry stole reservation")
			}
			for _, bad := range []string{"plugin", "instance", "proof", "location", "binding", "principal", "other"} {
				in, tag := confirmed, rebindPeer
				switch bad {
				case "plugin":
					tag = pluginTag{4}
				case "instance":
					in.Instance = uuid.NewString()
				case "proof":
					in.Proof = uuid.NewString()
				case "location":
					in.DB = strings.Repeat("b", 64)
				case "binding":
					in.Binding = sibling.Binding
				case "principal":
					in.Principal = uuid.NewString()
				case "other":
					in = old
				}
				if why := h.attach(in, &dvcSession{gen: uuid.NewString(), plugin: tag}); why == "" {
					t.Fatal("unexpected entry", bad)
				}
			}
			w := rebindWire(t, h, rebindPeer)
			gen := boundDVC(t, h, w, confirmed, nil)
			r := h.routes[b.Channel]
			if r == oldRoute || r.status()["can_dispatch"] != false || !r.matchesEndpoint() || r.db != strings.Repeat("b", 64) {
				t.Fatal("not fenced until Ready")
			}
			readyDVC(t, h, w, gen)
			var outcome string
			if err := h.monitor.history.db.QueryRow("SELECT outcome FROM channel_actions WHERE channel=? AND action='rebind'", b.Channel).Scan(&outcome); err != nil || outcome != "rebound" {
				t.Fatal("missing replacement audit", err, outcome)
			}
			if log, code := h.monitor.history.read(t.Context(), "/ui/log", url.Values{"channel": {b.Channel}}); code != 200 || log["count"] != 1 {
				t.Fatal("earlier history unavailable", code, log["count"])
			}
			if r.status()["can_dispatch"] != true || !r.protectedOnly || !r.credentialValid() {
				t.Fatal("not ready")
			}
			if h.routes[sibling.Channel] != sib || sib.status()["can_dispatch"] != true {
				t.Fatal("neighbor changed")
			}
			if oldRoute != nil && (oldRoute.credentialValid() || !oldRoute.revoked.Load() || r.token == revoked) {
				t.Fatal("old credential valid")
			}
			for _, in := range []dvcHello{old, confirmed} {
				if h.attach(in, &dvcSession{plugin: rebindPeer, gen: uuid.NewString()}) == "" {
					t.Fatal("replay")
				}
			}
			if _, why := reg.bind(b.Channel, b.DB, b.Instance, uuid.NewString(), file, time.Now()); why == "" {
				t.Fatal("old local form reentered")
			}
			if session != "" {
				var same int
				if err := reg.j.db.QueryRow("SELECT count(*) FROM file_channel WHERE channel=? AND session=?", b.Channel, session).Scan(&same); err != nil || same != 0 {
					t.Fatal("old file session still current")
				}
			}
			sendDVC(t, w, dClose, object{"generation": gen})
			receiveDVC(t, w, dClosed)
		})
		t.Run(fmt.Sprint("restart-file-", file), func(t *testing.T) {
			reg, h := openUnifiedStand(t, root)
			r := h.routes[fresh.Channel]
			if r == nil || !r.matchesEndpoint() || reg.disabled(fresh.Channel) || !r.protectedOnly || r.binding != fresh.Binding {
				t.Fatal("inconsistent journals")
			}
			if revoked != "" {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest("POST", "/mcp?channel="+old.Channel, nil)
				req.Header.Set("Authorization", "Bearer "+revoked)
				if !h.route(old.Channel, rec, req) || rec.Code != 404 {
					t.Fatal("stale MCP key")
				}
			}
			*fresh.Resume = true
			fresh.Attempt = uuid.NewString()
			w := localDVC(t, h)
			readyDVC(t, h, w, boundDVC(t, h, w, fresh, nil))
		})
	}
}

func TestRebindBlockers(t *testing.T) {
	h, old, fresh := rebindStand(t, t.TempDir(), true)
	reg := h.registry
	l := reg.lanes[old.Channel]
	confirmed := reserveCandidate(t, h, fresh)
	l.mutex.Lock()
	l.diag.waiters = map[*job]time.Time{&job{}: time.Now()}
	l.mutex.Unlock()
	deny := func() {
		if h.attach(confirmed, &dvcSession{gen: uuid.NewString(), plugin: rebindPeer}) == "" || reg.bindings[old.Channel].database != old.DB {
			t.Fatal("unsafe replacement")
		}
	}
	deny()
	l.mutex.Lock()
	clear(l.diag.waiters)
	l.mutex.Unlock()
	for _, j := range []*journal{reg.j, h.j} {
		id := uuid.NewString()
		if _, err := j.db.Exec("INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated) VALUES(?,?,'key','stub','execute_code','unknown',1,1)", id, old.Channel); err != nil {
			t.Fatal(err)
		}
		deny()
		if _, err := j.db.Exec("DELETE FROM operations WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
	}
	h.router.Lock()
	_, ok := h.reserved(old.Channel, time.Now().Add(refusalTTL))
	h.router.Unlock()
	if ok {
		t.Fatal("reserved after timeout")
	}
	deny()
}

func TestRebindChangedFileOwner(t *testing.T) {
	h, old, fresh := rebindStand(t, t.TempDir(), true)
	if !dvcUUID(challengeFor(t, h, fresh, rebindPeer)) {
		t.Fatal("missing challenge")
	}
	prev := manageCandidate(t, h.monitor, "rebind", old.Channel, "", 200)
	reg := h.registry
	old.Attempt = uuid.NewString()
	if _, why := reg.bind(old.Channel, old.DB, old.Instance, old.Attempt, true, time.Now()); why != "" {
		t.Fatal(why)
	}
	if why := reg.leave(old.Channel, old.Instance, old.Attempt, reg.receipt(old.Channel, old.Instance, old.Attempt), true); why != "released" {
		t.Fatal(why)
	}
	manageCandidate(t, h.monitor, "rebind", old.Channel, prev, 409)
	manageCandidate(t, h.monitor, "rebind", old.Channel, "", 409)
}

func TestRebindMismatchedRestore(t *testing.T) {
	root := t.TempDir()
	t.Run("replace", func(t *testing.T) {
		h, _, fresh := rebindStand(t, root, false)
		c := reserveCandidate(t, h, fresh)
		w := rebindWire(t, h, rebindPeer)
		gen := boundDVC(t, h, w, c, nil)
		readyDVC(t, h, w, gen)
		sendDVC(t, w, dClose, object{"generation": gen})
		receiveDVC(t, w, dClosed)
		if err := requireTransition(h.registry.j.db.Exec("UPDATE channel_revision SET revision=? WHERE name=?", uuid.NewString(), c.Channel)); err != nil {
			t.Fatal(err)
		}
	})
	reg, h := openUnifiedStand(t, root)
	in := testHello()
	if !reg.disabled(in.Channel) || h.routes[in.Channel] != nil {
		t.Fatal("partially restored channel is dispatchable")
	}
	if _, why := reg.bind(in.Channel, in.DB, in.Instance, in.Attempt, true, time.Now()); why != "channel_obsolete" {
		t.Fatal("file admission after partial restore", why)
	}
	if why := h.attach(in, &dvcSession{gen: uuid.NewString(), plugin: rebindPeer}); why == "" {
		t.Fatal("DVC admission after partial restore")
	}
}

// Only the child exits. Its trigger fires after writing dvc_binding and before
// updating channel_endpoint. The parent reopens both actual journals.
func TestRebindInterrupted(t *testing.T) {
	if root := os.Getenv("TOOLKIT_REBIND_CRASH_DIR"); root != "" {
		sqlite.MustRegisterScalarFunction("crash_before_endpoint", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
			os.Exit(116)
			return nil, nil
		})
		h, _, fresh := rebindStand(t, root, false)
		c := reserveCandidate(t, h, fresh)
		if _, err := h.registry.j.db.Exec("CREATE TRIGGER crash BEFORE INSERT ON channel_revision BEGIN SELECT crash_before_endpoint(); END"); err != nil {
			t.Fatal(err)
		}
		t.Fatal("did not reach fault", h.attach(c, &dvcSession{gen: uuid.NewString(), plugin: rebindPeer}))
	}
	root := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRebindInterrupted$")
	cmd.Env = append(os.Environ(), "TOOLKIT_REBIND_CRASH_DIR="+root)
	out, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.ExitCode() != 116 {
		t.Fatalf("no injected fault: %v, %s", err, out)
	}
	reg, h := openUnifiedStand(t, root)
	r := h.routes["test-a"]
	if reg.disabled("test-a") || r == nil || r.db != strings.Repeat("a", 64) || !r.matchesEndpoint() || r.ready || len(h.rebound) != 0 {
		t.Fatal("inconsistent recovery")
	}
}
