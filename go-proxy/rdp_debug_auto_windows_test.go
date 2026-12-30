package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpterminal"
)

// One proxy, two launches of the same database on the same port. Only the
// authenticated agent can supply the identity, separately from task_status.
func TestAgentDebugAutoRebind(t *testing.T) {
	for _, alias := range []string{"DefAlias", "TestCluster"} {
		t.Run(alias, func(t *testing.T) { checkAgentDebugRebind(t, alias) })
	}
}

func checkAgentDebugRebind(t *testing.T, alias string) {
	rights := []string{"list_1c", "ensure_toolkit", "debug_toolkit"}
	mode := rdplink.Access{Mode: "development", Isolated: true}
	rig := mockAccess(t, rights, rights, mode, mode)
	h := testDVCHub(t)
	rig.h.dvc = h
	term := rig.h.terminals["lab"]
	m := controlHello()
	m.Caps = append(m.Caps, dvcDebugCap)
	if alias != "DefAlias" {
		m.Caps = append(m.Caps, dvcDebugAliasCap)
	}
	cfg := dvcDebugConfig{Binding: m.Binding, DatabaseID: m.DB, Port: 1550, AutoInfobaseID: true}
	h.debugConfig = map[string]dvcDebugConfig{m.Channel: cfg}
	grant := agentProbe{Binding: m.Binding, Database: m.DB, Principal: m.Principal, Target: rdpops.Hash("fixture"), LoginHash: rdplink.Fingerprint([]byte("Tester"))}
	opt := rig.h.cfg.AgentTerminals["lab"]
	opt.Probes = map[string]agentProbe{m.Channel: grant}
	rig.h.cfg.AgentTerminals["lab"] = opt

	var proof atomic.Pointer[rdpterminal.DebugIdentity]
	var launch atomic.Value
	dbgs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cmd") == "getDbgAllTargetStates" {
			p := proof.Load()
			var req struct {
				Alias string `xml:"infoBaseAlias"`
			}
			if xml.NewDecoder(r.Body).Decode(&req) != nil || req.Alias != alias {
				t.Error("wrong database alias sent to dbgs")
			}
			var reply struct {
				XMLName xml.Name   `xml:"response"`
				Target  dbgsTarget `xml:"item>targetID"`
			}
			reply.Target = dbgsTarget{ID: p.TargetID, Type: p.Type, Number: p.Number, SessionID: p.SessionID, BaseID: p.BaseID, Alias: p.Alias}
			if err := xml.NewEncoder(w).Encode(reply); err != nil {
				t.Error(err)
			}
		}
	}))
	t.Cleanup(dbgs.Close)
	relay := &localDebugger{client: dbgsClient{endpoint: dbgs.URL, http: dbgs.Client()}}
	caps := mode.Handshake(term.caps, false)
	rig.serve = func(ctx context.Context, c net.Conn, _ *rdplink.Peer) error {
		return rdplink.Serve(ctx, c, caps, func() string { return "online" }, func(_ context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
			id := launch.Load().(string)
			switch method {
			case "task_status":
				var key string
				if rdplink.Decode(raw, &key) == nil && key == id {
					return json.Marshal(rdpterminal.Report{
						Operation: rdpops.Operation{ID: id, Kind: "ensure_toolkit", State: rdpops.Running},
						Process:   &rdplaunch.Status{PID: 1234, State: "running", Window: true, Debug: "ready"},
					})
				}
			case "debug_toolkit":
				var q rdpterminal.DebugRequest
				if rdplink.Decode(raw, &q) != nil || q.LaunchID != id || q.Channel != m.Channel || q.Port != cfg.Port || q.Number != 7 {
					t.Error("debug probe was not scoped to this launch and registration")
				} else if p := proof.Load(); p != nil {
					return json.Marshal(p)
				}
			}
			return nil, rdplink.ErrDenied
		})
	}
	session, disconnect := rig.connect(t, 7)
	rig.connect(t, 8) // Disable single-session background receipt checks.
	for i := range 2 {
		id := rdpKey(t)
		launch.Store(id)
		op, _, err := rig.h.ledger.Reserve(term.peer.PairID(), id, "ensure_toolkit", grant.Target, rdpops.Hash(id))
		if err != nil {
			t.Fatal(err)
		}
		job := agentJob{session: session, channel: m.Channel, target: grant.Target, loginHash: grant.LoginHash, debug: true}
		term.finishAction(op, job, rdpops.Running, "")
		*m.Resume = i != 0
		m.Instance, m.Attempt, m.Session = uuid.NewString(), uuid.NewString(), uuid.NewString()
		w := taggedDVC(t, h, pluginTag{7})
		w.debugRelay = true
		sendDVC(t, w, dHello, m)
		gen := receiveDVC(t, w, dWelcome)["generation"].(string)
		sendDVC(t, w, dBound, object{"generation": gen, "binding_id": m.Binding, "proxy_id": h.proxy,
			"debug": object{"number": 7, "port": cfg.Port, "instance": m.Instance}})
		readyDVC(t, h, w, gen)
		r := h.routes[m.Channel]
		client := dvcDebugClient(t, r, i == 1, uuid.NewString())
		refresh := func(p *rdpterminal.DebugIdentity) {
			t.Helper()
			proof.Store(p)
			done := make(chan object, 1)
			go func() { done <- term.taskStatus(t.Context(), id, session) }()
			resultDVC(t, w, gen, receiveDVC(t, w, dRequest), "42")
			got := <-done
			if got["toolkit"] != "ready" || p != nil && strings.Contains(string(rdpInput(got)), p.BaseID) {
				t.Fatal("lost ordinary readiness or disclosed private debug identity")
			}
			if p != nil {
				// No new READY yet, as when the 1C thread is stopped. An
				// explicit poll cannot probe again or revoke the same proof.
				if v := term.taskStatus(t.Context(), id, session); v["toolkit"] != "connected" {
					t.Fatal("expected a connected, busy form")
				}
			}
			readyDVC(t, h, w, gen)
		}
		refresh(nil) // Old agent: launch and form are ready, but no identity.
		if debugSSECall(t, client, "debug_status", object{}, true)["available"] != false {
			t.Fatal("inherited a debug identity without proof")
		}
		debugSSECall(t, client, "debug_attach", object{}, false)

		p := rdpterminal.DebugIdentity{BaseID: uuid.NewString(), SessionID: uuid.NewString(), TargetID: uuid.NewString(),
			Type: "ManagedClient", Alias: alias, Number: 7, Port: cfg.Port}
		refresh(&p)
		driveDVCRelay(t, w, gen, relay, "store")
		// The very first relay response must match the independent agent
		// observation, even if the session number and database are unchanged.
		impostor := p
		impostor.SessionID = uuid.NewString()
		proof.Store(&impostor)
		debugSSECall(t, client, "debug_attach", object{}, false)
		proof.Store(&p)
		if debugSSECall(t, client, "debug_status", object{}, true)["available"] != true || h.debugConfig[m.Channel] != cfg {
			t.Fatal("missing generation-local debug binding")
		}
		debugSSECall(t, client, "debug_attach", object{}, true)
		debugSSECall(t, client, "debug_detach", object{}, true)
		foreign := p
		foreign.BaseID = uuid.NewString()
		proof.Store(&foreign)
		debugSSECall(t, client, "debug_attach", object{}, false)
		if i == 0 {
			proof.Store(&p)
			term.mu.Lock()
			finished := term.jobs[id]
			report := finished.result.(rdpterminal.Report)
			report.Operation.State = rdpops.Succeeded
			finished.result = report
			term.jobs[id] = finished
			term.mu.Unlock()
			debugSSECall(t, client, "debug_attach", object{}, false)
		} else {
			proof.Store(&p)
			debugSSECall(t, client, "debug_attach", object{}, true)
			disconnect()
			if debugSSECall(t, client, "debug_status", object{}, true)["available"] != false {
				t.Fatal("lost agent still authorized the debugger")
			}
			debugSSECall(t, client, "debug_detach", object{}, true)
			debugSSECall(t, client, "debug_attach", object{}, false)
		}
		r.mu.Lock()
		stopped := r.active.stopped
		r.mu.Unlock()
		w.pipe.Close()
		<-stopped
		if _, err := rig.h.ledger.Update(term.peer.PairID(), id, rdpops.Succeeded); err != nil {
			t.Fatal(err)
		}
	}
}
