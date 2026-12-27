package main

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Two targets share the client session. The fake dbgs accepts a stop only
// from the original debug UI and never issues data to a different debugger.
type profileService struct {
	mu                                      sync.Mutex
	m                                       *measurement
	server                                  *httptest.Server
	debugger                                string
	starts, stops, attachments              int
	ready, replaceServer, lostStop, offline bool
}

func newProfileService(t *testing.T) *profileService {
	t.Helper()
	p := &profileService{m: measureFixture()}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if r.Header.Get(profileKeyHeader) != "" {
			t.Error("private header reached dbgs")
		}
		if p.offline {
			w.WriteHeader(503)
			return
		}
		switch cmd := r.URL.Query().Get("cmd"); cmd {
		case "getDbgAllTargetStates":
			fmt.Fprint(w, "<response>")
			for i, v := range p.m.targets {
				if i == 1 && p.replaceServer {
					v.ID = uuid.NewString()
				}
				fmt.Fprintf(w, "<item><targetID><id>%s</id><targetType>%s</targetType><seanceNo>7</seanceNo><seanceId>%s</seanceId><infoBaseInstanceID>%s</infoBaseInstanceID></targetID></item>", v.ID, v.Type, v.SessionID, v.BaseID)
			}
			fmt.Fprint(w, "</response>")
		case "attachDetachDbgTargets", "setMeasureMode":
			var body struct {
				UI     string `xml:"idOfDebuggerUI"`
				ID     string `xml:"measureModeSeanceID"`
				Attach bool   `xml:"attach"`
			}
			if err := xml.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			if cmd == "attachDetachDbgTargets" {
				if body.Attach {
					p.attachments++
				}
			} else if body.ID == uuid.Nil.String() {
				if body.UI != p.debugger || body.UI == "" {
					t.Error("debugger changed on stop")
				}
				p.stops++
				if p.lostStop {
					w.WriteHeader(503)
					return
				}
				p.ready = true
			} else {
				p.starts++
				p.debugger = body.UI
				p.m.id = body.ID
			}
		case "pingDebugUIParams":
			if !p.ready {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.URL.Query().Get("dbgui") != p.debugger {
				t.Error("wrong debugger in drain")
			}
			p.ready = false
			fmt.Fprint(w, "<response>"+measureEventXML(p.m, 0)+measureEventXML(p.m, 1)+"</response>")
		case "attachDebugUI":
			if p.starts > p.stops {
				fmt.Fprint(w, "<response><result>ibInDebug</result></response>")
			}
		case "detachDebugUI", "setBreakpoints":
		default:
			t.Error("unexpected dbgs call", cmd)
		}
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *profileService) counts(t *testing.T, stops int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.starts != 1 || p.attachments != 2 || p.stops != stops {
		t.Fatalf("dbgs: starts=%d attachments=%d stops=%d", p.starts, p.attachments, p.stops)
	}
}

type profileHandoffStand struct {
	reg     *channelRegistry
	hub     *dvcHub
	form    dvcHello
	service *profileService
	key     string
	port    int
}

func newHandoffStand(t *testing.T) *profileHandoffStand {
	t.Helper()
	svc := newProfileService(t)
	store, err := openProfiles(t.TempDir(), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.closeTransfers(); store.db.Close() })
	reg, hub := openUnifiedStand(t, t.TempDir())
	form := testHello()
	port := svc.server.Listener.Addr().(*net.TCPAddr).Port
	config := httpDebugConfig{DatabaseID: form.DB, InfobaseID: svc.m.targets[0].BaseID, Port: port, ShareFileProfiles: true}
	reg.cfg.DebugHTTPChannels = map[string]httpDebugConfig{form.Channel: config}
	reg.cfg.DebugFileChannels = []string{form.Channel}
	reg.cfg.DebugFileEndpoints = map[string]string{form.Channel: svc.server.URL}
	reg.cfg.fileDebugEndpoints = map[string]fileDebugEndpoint{form.Channel: {host: "127.0.0.1", port: port}}
	reg.cfg.debugFile, reg.cfg.fileProfiles = true, store
	return &profileHandoffStand{reg, hub, form, svc, uuid.NewString(), port}
}

func (h *profileHandoffStand) bind(t *testing.T, file bool) *lane {
	t.Helper()
	f := &h.form
	f.Attempt = uuid.NewString()
	b, why := h.reg.bind(f.Channel, f.DB, f.Instance, f.Attempt, file, time.Now())
	if why != "" {
		t.Fatal(why)
	}
	l := h.reg.lanes[f.Channel]
	if file {
		for end := time.Now().Add(5 * time.Second); l.isBlocked(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("file worker blocked")
			}
		}
		relayFileDebug(t, l.directory, dbgsClient{endpoint: h.service.server.URL, http: h.service.server.Client()})
	} else {
		receipt := h.reg.receipt(f.Channel, f.Instance, f.Attempt)
		if !h.reg.negotiateHTTPDebug(b, f.Instance, receipt, http.Header{httpDebugHeader: {fmt.Sprintf("%s/%d/7", receipt, h.port)}}) {
			t.Fatal("missing HTTP debugger")
		}
	}
	status := l.channelStatus()
	if status["debug_target_bound"] != true || (status["debug_profile_key_bound"] == true) != (h.reg.cfg.fileProfiles != nil) {
		t.Fatal("wrong debugger capability")
	}
	return l
}

func (h *profileHandoffStand) leave(t *testing.T, file bool) {
	t.Helper()
	f := h.form
	if why := h.reg.leave(f.Channel, f.Instance, f.Attempt, h.reg.receipt(f.Channel, f.Instance, f.Attempt), file); why != "released" {
		t.Fatal(why)
	}
	if row := h.reg.lanes[f.Channel].channelStatus(); row["debug_target_bound"] == true || row["debug_profile_key_bound"] == true {
		t.Fatal("stale capability")
	}
}

func (h *profileHandoffStand) start(t *testing.T, file bool, timeout int) (*mcp.ClientSession, object) {
	t.Helper()
	l := h.bind(t, file)
	s := connectProfile(t, l, h.reg, h.hub, false, h.key)
	if file {
		confirmFileProfile(t, s, l, "debug_attach", true)
	} else {
		debugSSECall(t, s, "debug_attach", object{}, true)
	}
	start := debugSSECall(t, s, "debug_measure_start", object{"include_server": true, "scenario": "transfer", "timeout_seconds": timeout}, true)
	ref := object{"measurement_id": start["measurement_id"]}
	h.service.counts(t, 0)
	return s, ref
}

func TestSharedProfileActiveHandoff(t *testing.T) {
	for _, file := range []bool{false, true} {
		t.Run(fmt.Sprintf("from_file_%v", file), func(t *testing.T) {
			h := newHandoffStand(t)
			first, ref := h.start(t, file, 30)
			first.Close()
			h.leave(t, file)
			l := h.bind(t, !file)
			next := connectProfile(t, l, h.reg, h.hub, true, h.key)
			other := connectProfile(t, l, h.reg, h.hub, false, uuid.NewString())
			debugSSECall(t, other, "debug_attach", object{}, false)
			if !file {
				debugSSECall(t, next, "debug_measure_recover", ref, false)
				confirmFileProfile(t, next, l, "debug_status", true)
			} else if debugSSECall(t, next, "debug_status", object{}, true)["available"] != true {
				t.Fatal("previous UI not found")
			}
			debugSSECall(t, other, "debug_measure_recover", ref, false)
			debugSSECall(t, next, "debug_measure_recover", object{"measurement_id": uuid.NewString()}, false)
			h.service.mu.Lock()
			h.service.replaceServer = true
			h.service.mu.Unlock()
			debugSSECall(t, next, "debug_measure_recover", ref, false)
			h.service.mu.Lock()
			h.service.replaceServer = false
			h.service.mu.Unlock()
			reclaimed := debugSSECall(t, next, "debug_measure_recover", ref, true)
			if reclaimed["measurement_id"] != ref["measurement_id"] {
				t.Fatal("new measurement")
			}
			extended := debugSSECall(t, next, "debug_measure_extend", object{"measurement_id": ref["measurement_id"], "timeout_seconds": 5}, true)
			before, _ := time.Parse(time.RFC3339Nano, reclaimed["deadline"].(string))
			after, _ := time.Parse(time.RFC3339Nano, extended["deadline"].(string))
			if after.Sub(before) != 5*time.Second {
				t.Fatal("deadline lost")
			}
			if debugSSECall(t, next, "debug_measure_results", ref, true)["active"] != true {
				t.Fatal("not active")
			}
			debugSSECall(t, other, "debug_measure_stop", ref, false)
			h.service.counts(t, 0)
			for range 2 {
				done := debugSSECall(t, next, "debug_measure_stop", ref, true)
				if done["total_rows"] != float64(2) || done["partial"] != false || done["all_targets_received"] != true {
					t.Fatal("missing client or server data", done)
				}
			}
			debugSSECall(t, next, "debug_measure_clear", ref, true)
			debugSSECall(t, next, "debug_detach", object{}, true)
			debugSSECall(t, next, "debug_measure_results", ref, true)
			debugSSECall(t, other, "debug_measure_results", ref, false)
			h.service.counts(t, 1)
			if h.reg.cfg.fileProfiles.hasTransfer(l.name) {
				t.Fatal("reservation retained")
			}
			dispatchCount(t, h.reg.j, "SELECT count(*) FROM file_dispatch", 1)
			dispatchCount(t, h.reg.j, "SELECT count(*) FROM http_delivery", 0)
		})
	}
}

func TestSharedProfileDeadline(t *testing.T) {
	for _, scenario := range []string{"manual", "timeout", "missing_service", "lost_stop_reply", "shutdown"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHandoffStand(t)
			s, ref := h.start(t, false, 30)
			store := h.reg.cfg.fileProfiles
			id := ref["measurement_id"].(string)
			d := h.reg.lanes[h.form.Channel].httpDebug
			d.mu.Lock()
			scope := d.profileChannel
			d.mu.Unlock()
			expected, stops, partial := "timeout", 1, false
			switch scenario {
			case "manual":
				// Let the timer expire while the manual caller has the lock.
				// The timer callback will then observe the settled result.
				d.mu.Lock()
				m := d.session.measure
				m.meta.Deadline = time.Now().Add(20 * time.Millisecond)
				d.schedule(m)
				time.Sleep(time.Until(m.meta.Deadline) + time.Millisecond)
				raw, _ := json.Marshal(ref)
				_, err := d.profileCall(t.Context(), d.owner, d.number, scope, "debug_measure_stop", raw, nil)
				d.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				debugSSECall(t, s, "debug_measure_stop", ref, true)
				expected = "manual"
			case "lost_stop_reply":
				h.service.mu.Lock()
				h.service.lostStop = true
				h.service.mu.Unlock()
				debugSSECall(t, s, "debug_measure_stop", ref, false)
				debugSSECall(t, s, "debug_measure_stop", ref, false)
				expected, partial = "manual", true
			default:
				s.Close()
				h.leave(t, false)
				item, ok := store.transfers.Load(h.form.Channel)
				if !ok {
					t.Fatal("transfer not retained")
				}
				x := item.(*profileTransfer)
				select {
				case <-x.ready:
				case <-time.After(4 * time.Second):
					t.Fatal("old registration still holds measurement")
				}
				if scenario == "shutdown" {
					store.closeTransfers()
					expected = "shutdown"
				} else {
					if scenario == "missing_service" {
						h.service.mu.Lock()
						h.service.offline = true
						h.service.mu.Unlock()
						stops, partial = 0, true
					}
					w := &x.waiting
					w.mu.Lock()
					if w.session == nil {
						w.mu.Unlock()
						t.Fatal("lost measurement")
					}
					m := w.session.measure
					m.meta.Deadline = time.Now().Add(20 * time.Millisecond)
					w.schedule(m)
					w.mu.Unlock()
				}
			}
			for end := time.Now().Add(5 * time.Second); store.hasTransfer(h.form.Channel); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("reservation retained")
				}
			}
			h.service.counts(t, stops)
			saved, err := store.load(scope, id)
			if err != nil || saved.meta.Reason != expected || saved.meta.Partial != partial || partial && saved.meta.Collection != "unknown" {
				t.Fatal("wrong outcome", err, saved)
			}
			var n int
			if err := store.db.QueryRow("SELECT count(*) FROM measurements WHERE id=? AND finished IS NOT NULL", id).Scan(&n); err != nil || n != 1 {
				t.Fatal("duplicate profile", n, err)
			}
		})
	}
}

// Recovery transfers responsibility for the deadline and for detaching the
// original UI. Neither ending a session nor a late timer may stop it twice.
func TestSharedProfileRecoveredCleanup(t *testing.T) {
	for _, file := range []bool{false, true} {
		for _, reason := range []string{"detach", "timeout"} {
			t.Run(fmt.Sprintf("from_file_%v/%s", file, reason), func(t *testing.T) {
				h := newHandoffStand(t)
				first, ref := h.start(t, file, 30)
				first.Close()
				h.leave(t, file)
				l := h.bind(t, !file)
				next := connectProfile(t, l, h.reg, h.hub, true, h.key)
				var d *localDebugger
				if file {
					d = &l.httpDebug.localDebugger
				} else {
					d = &l.debugger.localDebugger
					confirmFileProfile(t, next, l, "debug_status", true)
				}
				debugSSECall(t, next, "debug_measure_recover", ref, true)
				other := connectProfile(t, l, h.reg, h.hub, false, uuid.NewString())
				debugSSECall(t, other, "debug_detach", object{}, false)
				h.service.counts(t, 0)
				if reason == "detach" {
					debugSSECall(t, next, "debug_detach", object{}, true)
				} else {
					next.Close()
					d.mu.Lock()
					m := d.session.measure
					m.meta.Deadline = time.Now().Add(20 * time.Millisecond)
					d.schedule(m)
					d.mu.Unlock()
				}
				for end := time.Now().Add(5 * time.Second); d.profiles.hasTransfer(l.name); time.Sleep(10 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatal("measurement still active after", reason)
					}
				}
				d.mu.Lock()
				clean := d.session == nil && d.timer == nil && d.transfer == nil && (file || l.debugger.binding == nil)
				d.mu.Unlock()
				if !clean {
					t.Fatal("retained session or deadline after", reason)
				}
				reader := connectProfile(t, l, h.reg, h.hub, false, h.key)
				list := debugSSECall(t, reader, "debug_measure_list", object{}, true)["items"].([]any)
				if len(list) != 1 || list[0].(object)["reason"] != reason || list[0].(object)["measurement_id"] != ref["measurement_id"] {
					t.Fatal("missing history after", reason, list)
				}
				debugSSECall(t, reader, "debug_measure_recover", ref, false)
				debugSSECall(t, other, "debug_measure_results", ref, false)
				h.service.counts(t, 1)
			})
		}
	}
}

func TestSharedProfileRejectForeignForm(t *testing.T) {
	h := newHandoffStand(t)
	first, ref := h.start(t, false, 30)
	first.Close()
	h.leave(t, false)
	original := h.form.Instance
	h.form.Instance = uuid.NewString()
	wrong := connectProfile(t, h.bind(t, true), h.reg, h.hub, true, h.key)
	confirmFileProfile(t, wrong, h.reg.lanes[h.form.Channel], "debug_status", false)
	debugSSECall(t, wrong, "debug_measure_recover", ref, false)
	debugSSECall(t, wrong, "debug_measure_stop", ref, false)
	h.service.counts(t, 0)
	wrong.Close()
	h.leave(t, true)
	h.form.Instance = original
	correct := connectProfile(t, h.bind(t, false), h.reg, h.hub, false, h.key)
	debugSSECall(t, correct, "debug_measure_recover", ref, true)
	debugSSECall(t, correct, "debug_measure_stop", ref, true)
	h.service.counts(t, 1)
}

func TestSharedProfileNoStore(t *testing.T) {
	for _, file := range []bool{false, true} {
		t.Run(fmt.Sprint(file), func(t *testing.T) {
			h := newHandoffStand(t)
			h.reg.cfg.fileProfiles = nil
			l := h.bind(t, file)
			s := connectProfile(t, l, h.reg, h.hub, false, h.key)
			if file {
				confirmFileProfile(t, s, l, "debug_attach", true)
			} else {
				debugSSECall(t, s, "debug_attach", object{}, true)
			}
			status := debugSSECall(t, s, "debug_status", object{}, true)
			if status["available"] != true || status["profiles_available"] != false {
				t.Fatal("missing journal status", status)
			}
			tools, err := s.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			advertised := false
			for _, tool := range tools.Tools {
				advertised = advertised || tool.Name == "debug_measure_start"
			}
			// HTTP hides unavailable tools. The established file catalog
			// keeps its names and returns explicit errors.
			if advertised != file {
				t.Fatal("unexpected publication without profile journal")
			}
			if file {
				debugSSECall(t, s, "debug_measure_start", object{}, false)
				debugSSECall(t, s, "debug_measure_recover", object{"measurement_id": uuid.NewString()}, false)
				debugSSECall(t, s, "debug_measure_list", object{}, false)
			}
			debugSSECall(t, s, "debug_detach", object{}, true)
			h.service.mu.Lock()
			defer h.service.mu.Unlock()
			if h.service.starts != 0 || h.service.stops != 0 {
				t.Fatal("started without journal")
			}
		})
	}
}
