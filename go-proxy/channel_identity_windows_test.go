package main

import (
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openUnifiedStand(t *testing.T, root string) (*channelRegistry, *dvcHub) {
	t.Helper()
	reg := testRegistry(t, root, nil)
	idx, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultSettings()
	cfg.journal = filepath.Join(root, "operations.sqlite3")
	removal, err := openRemoval(cfg, reg.j, reg.monitor, reg.router, reg.lanes, reg.servers)
	if err != nil {
		t.Fatal(err)
	}
	cfg.removedChannels = removal.removed
	reg.monitor.removal = removal
	removal.registry = reg
	h, err := openDVC(cfg, reg.router, reg.lanes, reg, idx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.j.close)
	h.connectMonitor(reg.monitor)
	return reg, h
}

func TestUnifiedChannelAdapters(t *testing.T) {
	root := t.TempDir()
	m := testHello()
	t.Run("handoffs", func(t *testing.T) {
		reg, h := openUnifiedStand(t, root)
		var token string
		for i, via := range []routeTransport{routeHTTP, routeFile, routeDVC, routeHTTP, routeDVC, routeFile, routeHTTP} {
			m.Attempt = uuid.NewString()
			req := httptest.NewRequest("POST", "/mcp?channel="+m.Channel, nil)
			if via == routeDVC {
				w := localDVC(t, h)
				gen := boundDVC(t, h, w, m, nil)
				readyDVC(t, h, w, gen)
				r := h.routes[m.Channel]
				if token != "" && token != r.token {
					t.Fatal("credential changed")
				}
				token = r.token
				if !r.matchesEndpoint() || reg.monitor.visible()[m.Channel].dvc != r {
					t.Fatal("wrong protected owner")
				}
				rec := httptest.NewRecorder()
				if !h.route(m.Channel, rec, req) || rec.Code != 404 {
					t.Fatal("anonymous DVC access")
				}
				if _, why := reg.bind(m.Channel, m.DB, m.Instance, uuid.NewString(), false, time.Now()); why == "" {
					t.Fatal("simultaneous routes")
				}
				if row, _ := reg.lanes[m.Channel].summary(time.Now()); row != nil {
					t.Fatal("parked lane visible")
				}
				sendDVC(t, w, dClose, object{"generation": gen})
				receiveDVC(t, w, dClosed)
				*m.Resume = true
				continue
			}
			file := via == routeFile
			if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, file, time.Now()); why != "" {
				t.Fatalf("step %d: %s", i, why)
			}
			l := reg.lanes[m.Channel]
			if l.fileChannel != file || l.parked || reg.monitor.visible()[m.Channel].dvc != nil {
				t.Fatal("wrong local route", i)
			}
			if h.route(m.Channel, httptest.NewRecorder(), req) {
				t.Fatal("inactive DVC intercepted request", i)
			}
			competitor := m
			competitor.Attempt = uuid.NewString()
			if h.attach(competitor, &dvcSession{gen: uuid.NewString()}) == "" {
				t.Fatal("DVC displaced local form")
			}
			if got := reg.leave(m.Channel, m.Instance, m.Attempt, reg.receipt(m.Channel, m.Instance, m.Attempt), file); got != "released" {
				t.Fatal(got)
			}
		}
	})
	t.Run("restart", func(t *testing.T) {
		reg, h := openUnifiedStand(t, root)
		if _, why := reg.bind(m.Channel, strings.Repeat("c", 64), m.Instance, uuid.NewString(), false, time.Now()); why == "" {
			t.Fatal("database changed")
		}
		forged := m
		forged.Principal = uuid.NewString()
		if h.attach(forged, &dvcSession{gen: uuid.NewString()}) == "" {
			t.Fatal("principal changed")
		}
		m.Attempt = uuid.NewString()
		w := localDVC(t, h)
		gen := boundDVC(t, h, w, m, nil)
		readyDVC(t, h, w, gen)
		sendDVC(t, w, dClose, object{"generation": gen})
		receiveDVC(t, w, dClosed)
		if _, why := reg.bind(m.Channel, m.DB, m.Instance, uuid.NewString(), false, time.Now()); why != "" {
			t.Fatal(why)
		}
	})
}

func TestObsoleteChannelIsIsolated(t *testing.T) {
	root := t.TempDir()
	m := testHello()
	t.Run("legacy", func(t *testing.T) {
		reg, h := openUnifiedStand(t, root)
		if _, err := reg.j.db.Exec("INSERT INTO channel_binding(name,database_id,file,dynamic) VALUES(?,?,0,1)", m.Channel, m.DB); err != nil {
			t.Fatal(err)
		}
		if _, err := h.j.db.Exec("INSERT INTO dvc_binding(name,binding,principal,db,generation,bound) VALUES(?,?,?,?,?,1)", m.Channel, m.Binding, m.Principal, strings.Repeat("b", 64), uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	})
	for i := 0; i < 2; i++ {
		t.Run("open", func(t *testing.T) {
			reg, h := openUnifiedStand(t, root)
			if !reg.disabled(strings.ToUpper(m.Channel)) || !reg.monitor.visible()[m.Channel].obsolete {
				t.Fatal("obsolete channel not marked")
			}
			if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, true, time.Now()); why != "channel_obsolete" {
				t.Fatal(why)
			}
			if h.attach(m, &dvcSession{gen: uuid.NewString()}) == "" {
				t.Fatal("DVC accepted")
			}
			if _, why := reg.bind("neighbor", m.DB, m.Instance, uuid.NewString(), false, time.Now()); why != "" {
				t.Fatal(why)
			}
			var original string
			if err := reg.j.db.QueryRow("SELECT database_id FROM channel_binding WHERE name=?", m.Channel).Scan(&original); err != nil || original != m.DB {
				t.Fatal("original changed")
			}
		})
	}
}

func TestMissingProtectedJournalCannotReassignChannel(t *testing.T) {
	root := t.TempDir()
	m := testHello()
	t.Run("partial restore", func(t *testing.T) {
		reg, h := openUnifiedStand(t, root)
		if _, err := reg.j.db.Exec("INSERT INTO channel_endpoint VALUES(?,?,?,?,?)", m.Channel, m.DB, h.proxy, m.Binding, m.Principal); err != nil {
			t.Fatal(err)
		}
	})
	reg, h := openUnifiedStand(t, root)
	if !reg.disabled(m.Channel) {
		t.Fatal("missing peer was ignored")
	}
	if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, false, time.Now()); why != "channel_obsolete" {
		t.Fatal(why)
	}
	called := false
	c := channelConnector{registry: reg, protected: h, local: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true })}
	for _, path := range []string{"/mcp", "/1c/poll", "/1c/result", "/mcp/message"} {
		w := httptest.NewRecorder()
		c.ServeHTTP(w, httptest.NewRequest("POST", path+"?channel="+strings.ToUpper(m.Channel), nil))
		if w.Code != 404 || called {
			t.Fatal("obsolete handler reached", path)
		}
	}
	c.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/ui/?channel="+m.Channel, nil))
	if !called {
		t.Fatal("monitor unavailable")
	}
}

func TestDroppedIdleChannelRejectsLateResume(t *testing.T) {
	reg, h := openUnifiedStand(t, t.TempDir())
	m := testHello()
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[m.Channel]
	r.mu.Lock()
	stopped := r.active.stopped
	r.mu.Unlock()
	w.pipe.Close()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("idle lease was not released")
	}
	*m.Resume = true
	if h.attach(m, &dvcSession{gen: uuid.NewString()}) == "" {
		t.Fatal("ended attempt resumed")
	}
	a := uuid.NewString()
	if _, why := reg.bind(m.Channel, m.DB, m.Instance, a, false, time.Now()); why != "" {
		t.Fatal(why)
	}
	m.Attempt = uuid.NewString()
	if h.attach(m, &dvcSession{gen: uuid.NewString()}) == "" {
		t.Fatal("late reconnect displaced form")
	}
	if reg.leave(m.Channel, m.Instance, a, reg.receipt(m.Channel, m.Instance, a), false) != "released" {
		t.Fatal("wrong owner")
	}
	w = localDVC(t, h)
	gen = boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
}

func TestRemovedChannelCannotResumeProtectedRoute(t *testing.T) {
	root := t.TempDir()
	m := testHello()
	t.Run("committed", func(t *testing.T) {
		reg, h := openUnifiedStand(t, root)
		w := localDVC(t, h)
		gen := boundDVC(t, h, w, m, nil)
		readyDVC(t, h, w, gen)
		sendDVC(t, w, dClose, object{"generation": gen})
		receiveDVC(t, w, dClosed)
		if _, err := reg.j.db.Exec("INSERT INTO channel_removal VALUES(1,?,'path','before','after')", m.Channel); err != nil {
			t.Fatal(err)
		}
		if err := reg.monitor.removal.complete(m.Channel, true); err != nil {
			t.Fatal(err)
		}
	})
	reg, h := openUnifiedStand(t, root)
	if h.routes[m.Channel] != nil || reg.disabled(m.Channel) {
		t.Fatal("deleted route restored")
	}
	*m.Resume = true
	if h.attach(m, &dvcSession{gen: uuid.NewString()}) == "" {
		t.Fatal("resume restored deleted name")
	}
}

func TestChannelPreviewExpiresOnRouteChange(t *testing.T) {
	l := newLane("alpha")
	m := &proxyMonitor{}
	target := actionTarget{lane: l}
	a, ok := m.stateLocked(target, "reset", time.Now())
	if !ok {
		t.Fatal("preview unavailable")
	}
	l.registration.route.generation++
	b, ok := m.stateLocked(target, "reset", time.Now())
	if !ok || b.RouteGeneration == a.RouteGeneration {
		t.Fatal("stale preview")
	}
	l.parked = true
	if l.manageableLocked("reset", time.Now()) || l.manageableLocked("delete", time.Now()) {
		t.Fatal("inactive route manageable")
	}
}

func TestNegotiatedChannelClose(t *testing.T) {
	for _, enable := range []bool{false, true} {
		h := testDVCHub(t)
		m := testHello()
		if enable {
			m.Caps = append(append([]string{}, m.Caps...), "close_ack")
		}
		w := localDVC(t, h)
		sendDVC(t, w, dHello, m)
		welcome := receiveDVC(t, w, dWelcome)
		if strings.Contains(fmt.Sprint(welcome["caps"]), "close_ack") != enable {
			t.Fatal(welcome["caps"])
		}
		gen := welcome["generation"].(string)
		sendDVC(t, w, dBound, object{"binding_id": m.Binding, "generation": gen, "proxy_id": h.proxy})
		readyDVC(t, h, w, gen)
		sendDVC(t, w, dClose, object{"generation": gen})
		if receiveDVC(t, w, dClosed)["generation"] != gen {
			t.Fatal("wrong close generation")
		}
	}
}

func TestFilePresenceExpiresWithLease(t *testing.T) {
	l := newLane("alpha")
	l.fileChannel = true
	l.directory = "session"
	l.registration.database = strings.Repeat("a", 64)
	now := time.Now()
	l.presence = presenceSnapshot{session: l.directory, forms: map[string]formObservation{"form": {seen: now}}}
	owners := new(channelOwners)
	bind := func(attempt string, at time.Time) {
		lease, reason := owners.reserve(channelBinding{name: l.name, database: l.registration.database}, routeFile, "form", attempt)
		if reason != "" || !lease.commit() {
			t.Fatal(reason)
		}
		l.registration.route = lease.stamp()
		l.registration.forms = map[string]formConnection{"form": {attempt: attempt, lease: lease, seen: at, monitor: formDetails{started: at}}}
	}
	check := func(n int) {
		t.Helper()
		row := object{"info": channelInfo{Connection: "file"}}
		if l.channelStatus()["session_count"] != n || !l.describeRegistration(row, now) || row["session_count"] != n {
			t.Fatal("wrong form count", n, row)
		}
	}
	bind("one", now.Add(-time.Second))
	check(1)
	l.registration.forms["form"].release()
	delete(l.registration.forms, "form")
	check(0)
	bind("two", now.Add(time.Millisecond))
	check(0)
	l.presence.forms["form"] = formObservation{seen: now.Add(2 * time.Millisecond)}
	check(1)
}

func TestChannelCommitRecovery(t *testing.T) {
	for _, cut := range []string{"before", "unconfirmed", "confirmed", "indexed", "foreign", "legacy", "legacy-conflict"} {
		t.Run(cut, func(t *testing.T) {
			root := t.TempDir()
			m := testHello()
			if dir := os.Getenv("TEST_CHANNEL_CRASH_DIR"); dir != "" {
				if err := json.Unmarshal([]byte(os.Getenv("TEST_CHANNEL_HELLO")), &m); err != nil {
					t.Fatal(err)
				}
				reg, h := openUnifiedStand(t, dir)
				if cut != "legacy" {
					if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, false, time.Now()); why != "" {
						t.Fatal(why)
					}
					if reg.leave(m.Channel, m.Instance, m.Attempt, reg.receipt(m.Channel, m.Instance, m.Attempt), false) != "released" {
						t.Fatal("leave")
					}
				}
				if cut == "before" {
					if _, err := h.j.db.Exec("CREATE TRIGGER fail_link BEFORE INSERT ON dvc_link BEGIN SELECT RAISE(ABORT,'interrupted'); END"); err != nil {
						t.Fatal(err)
					}
					if _, err := h.install(m, uuid.NewString()); err == nil {
						t.Fatal("missing fault")
					}
					os.Exit(23)
				}
				route, err := h.install(m, uuid.NewString())
				if err != nil {
					t.Fatal(err)
				}
				if cut == "unconfirmed" {
					os.Exit(23)
				}
				if _, err = h.j.db.Exec("UPDATE dvc_binding SET bound=1"); err != nil {
					t.Fatal(err)
				}
				switch cut {
				case "indexed":
					if !route.confirmEndpoint() {
						t.Fatal("index")
					}
				case "foreign":
					_, err = reg.j.db.Exec("UPDATE channel_store SET id=?", uuid.NewString())
				case "legacy", "legacy-conflict":
					_, err = h.j.db.Exec("DROP TABLE dvc_link")
				}
				if err != nil {
					t.Fatal(err)
				}
				os.Exit(23) // Simulate loss of process without closing either journal.
			}
			payload, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestChannelCommitRecovery$/^"+cut+"$")
			child.Env = append(os.Environ(), "TEST_CHANNEL_CRASH_DIR="+root, "TEST_CHANNEL_HELLO="+string(payload))
			output, err := child.CombinedOutput()
			if child.ProcessState == nil || child.ProcessState.ExitCode() != 23 {
				t.Fatal(err, string(output))
			}
			for i := 0; i < 2; i++ {
				t.Run("reopen", func(t *testing.T) {
					reg, h := openUnifiedStand(t, root)
					r := h.routes[m.Channel]
					if cut == "before" {
						if r != nil || reg.disabled(m.Channel) {
							t.Fatal("partial transaction")
						}
						return
					}
					if cut == "foreign" || cut == "legacy-conflict" {
						if r != nil || !reg.disabled(m.Channel) {
							t.Fatal("merged by name")
						}
						return
					}
					if r == nil || reg.disabled(m.Channel) {
						t.Fatal("missing route")
					}
					if cut == "unconfirmed" {
						if r.matchesEndpoint() || r.canYield(m.Channel, m.DB) {
							t.Fatal("premature admission")
						}
						if i == 0 {
							return
						}
						m.Attempt = uuid.NewString()
						w := localDVC(t, h)
						gen := boundDVC(t, h, w, m, nil)
						readyDVC(t, h, w, gen)
						sendDVC(t, w, dClose, object{"generation": gen})
						receiveDVC(t, w, dClosed)
					}
					if !r.matchesEndpoint() || !r.canYield(m.Channel, m.DB) {
						t.Fatal("confirmed identity unavailable")
					}
				})
			}
		})
	}
}

func TestChannelLeaseLossAndStatus(t *testing.T) {
	for _, file := range []bool{true, false} {
		t.Run(map[bool]string{true: "disk", false: "http"}[file], func(t *testing.T) {
			reg, _ := openUnifiedStand(t, t.TempDir())
			m := testHello()
			start := time.Now()
			bind := func(id, attempt string, via bool, at time.Time) string {
				b, why := reg.bind(m.Channel, m.DB, id, attempt, via, at)
				return b.registrationReason(m.Channel, m.DB, why)
			}
			if why := bind(m.Instance, m.Attempt, file, start); why != "" {
				t.Fatal(why)
			}
			l := reg.lanes[m.Channel]
			if !file {
				state := l.channelStatus()
				if state["current_transport"] != "http" || state["can_dispatch"] != true || len(l.ready) != 0 {
					t.Fatal(state)
				}
			}
			if b, why := reg.bind(m.Channel, strings.Repeat("c", 64), uuid.NewString(), uuid.NewString(), file, start); b.registrationReason(m.Channel, strings.Repeat("c", 64), why) != "channel_conflict" {
				t.Fatal(why)
			}
			// Legacy form never sends a leave. Second form refreshes before expiry.
			other, attempt := uuid.NewString(), uuid.NewString()
			if why := bind(other, attempt, file, start.Add(time.Second)); why != "" {
				t.Fatal(why)
			}
			expired := start.Add(registrationTTL)
			if why := bind(uuid.NewString(), uuid.NewString(), !file, expired); why != "channel_busy" {
				t.Fatal(why)
			}
			if why := bind(other, attempt, file, expired); why != "" {
				t.Fatal(why)
			}
			if why := bind(m.Instance, uuid.NewString(), !file, expired.Add(registrationTTL)); why != "" {
				t.Fatal(why)
			}
			if why := bind(other, attempt, file, expired.Add(registrationTTL)); why == "" {
				t.Fatal("old poll reclaimed route")
			}
			if row, _ := l.summary(expired.Add(registrationTTL)); row != nil {
				t.Fatal("retired lane visible")
			}
		})
	}
}
