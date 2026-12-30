package main

import (
	"slices"
	"testing"

	"github.com/google/uuid"
)

// Simulate the two loopback services independently. The terminal announces
// the configured port, but that alone cannot authorize the PC's history.
func TestDVCDebugTerminalProfiles(t *testing.T) {
	for _, variant := range []string{"same", "other-client", "other-session", "other-base", "ambiguous", "pc-ambiguous", "pc-unavailable"} {
		t.Run(variant, func(t *testing.T) {
			h := newHandoffStand(t)
			before, ref := h.start(t, false, 30)
			debugSSECall(t, before, "debug_measure_stop", ref, true)
			debugSSECall(t, before, "debug_measure_clear", ref, true)
			debugSSECall(t, before, "debug_detach", object{}, true)
			before.Close()
			h.leave(t, false)

			terminal := newProfileService(t)
			h.service.mu.Lock()
			terminal.m.targets = slices.Clone(h.service.m.targets)
			h.service.offline = variant == "pc-unavailable"
			if variant == "other-base" {
				// Change only the service response. The two admin pins must
				// match or shared profiles are disabled at registration.
				h.service.m.targets[0].BaseID = uuid.NewString()
			}
			if variant == "pc-ambiguous" {
				other := h.service.m.targets[0]
				other.ID = uuid.NewString()
				h.service.m.targets = append(h.service.m.targets, other)
			}
			h.service.mu.Unlock()
			client := &terminal.m.targets[0]
			switch variant {
			case "other-client":
				client.ID = uuid.NewString()
			case "other-session":
				client.SessionID = uuid.NewString()
			case "ambiguous":
				other := *client
				other.ID = uuid.NewString()
				terminal.m.targets = append(terminal.m.targets, other)
			}
			m := controlHello()
			m.Instance, m.Channel, m.DB = h.form.Instance, h.form.Channel, h.form.DB
			m.Caps = append(m.Caps, dvcDebugCap)
			h.hub.profiles = h.reg.cfg.fileProfiles
			h.hub.debugConfig = map[string]dvcDebugConfig{m.Channel: {
				Binding: m.Binding, DatabaseID: m.DB, InfobaseID: client.BaseID,
				Port: h.port, ShareLocalProfiles: true,
			}}
			w := localDVC(t, h.hub)
			w.debugRelay = true
			sendDVC(t, w, dHello, m)
			gen := receiveDVC(t, w, dWelcome)["generation"].(string)
			sendDVC(t, w, dBound, object{
				"generation": gen, "binding_id": m.Binding, "proxy_id": h.hub.proxy,
				"debug": object{"port": h.port, "number": client.Number, "instance": m.Instance},
			})
			readyDVC(t, h.hub, w, gen)
			relay := &localDebugger{client: dbgsClient{endpoint: terminal.server.URL, http: terminal.server.Client()}}
			driveDVCRelay(t, w, gen, relay, "store")
			r := h.hub.routes[m.Channel]
			owner := dvcDebugClient(t, r, true, h.key)
			other := dvcDebugClient(t, r, false, uuid.NewString())
			available, shared := variant != "ambiguous", variant == "same"
			checkStatus := func(attached bool) {
				t.Helper()
				status := debugSSECall(t, owner, "debug_status", object{}, true)
				if status["available"] != available || available && status["attached"] != attached {
					t.Fatal("wrong terminal availability", status)
				}
				if available && !shared {
					if status["profiles_available"] != false || status["profiles_reason"] != "shared profile target unavailable or changed" {
						t.Error("wrong shared profile diagnostic", status)
					}
				} else if status["profiles_available"] == false || status["profiles_reason"] != nil {
					t.Error("unexpected shared profile diagnostic", status)
				}
			}
			checkStatus(false)
			debugSSECall(t, owner, "debug_measure_results", ref, shared)
			debugSSECall(t, other, "debug_measure_results", ref, false)
			debugSSECall(t, owner, "debug_attach", object{}, available)
			if available {
				checkStatus(true)
				if v := debugSSECall(t, other, "debug_status", object{}, true); v["available"] != false || v["profiles_reason"] != nil || v["target"] != nil {
					t.Fatal("foreign session saw the attached target", v)
				}
				debugSSECall(t, other, "debug_detach", object{}, false)
				if !shared {
					debugSSECall(t, owner, "debug_measure_start", object{}, false)
				}
				debugSSECall(t, owner, "debug_detach", object{}, true)
			}
			if catalogCall(t, owner, "get_channel_status", object{})["channel"] != m.Channel {
				t.Fatal("debug failure affected the form")
			}
			dispatchCount(t, h.hub.j, "SELECT count(*) FROM dvc_delivery", 0)
			h.service.counts(t, 1)
			terminal.mu.Lock()
			defer terminal.mu.Unlock()
			want := 0
			if available {
				want = 1
			}
			if terminal.starts != 0 || terminal.stops != 0 || terminal.attachments != want {
				t.Fatal("unexpected action on the terminal")
			}
		})
	}
}
