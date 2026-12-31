package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testDVCConfig(m dvcHello) dvcDebugConfig {
	return dvcDebugConfig{Binding: m.Binding, DatabaseID: m.DB, Port: 1550, InfobaseID: uuid.NewString()}
}

func TestDVCDebugSettings(t *testing.T) {
	m := controlHello()
	for _, tc := range []string{"valid", "missing-local", "wrong-local-port", "other-local-target", "other-local-db", "port-range", "invalid-db", "missing-target", "missing-binding", "duplicate-binding", "case-conflict"} {
		t.Run(tc, func(t *testing.T) {
			cfg := defaultSettings()
			cfg.RDP = true
			d := testDVCConfig(m)
			d.ShareLocalProfiles = true
			local := httpDebugConfig{Port: d.Port, DatabaseID: d.DatabaseID, InfobaseID: d.InfobaseID}
			cfg.DebugDVCChannels = map[string]dvcDebugConfig{}
			switch tc {
			case "wrong-local-port":
				local.Port++
			case "other-local-target":
				local.InfobaseID = uuid.NewString()
			case "other-local-db":
				local.DatabaseID = strings.Repeat("c", 64)
			case "port-range":
				d.Port, local.Port = 65536, 65536
			case "invalid-db":
				d.DatabaseID, local.DatabaseID = "bad", "bad"
			case "missing-target":
				d.InfobaseID, local.InfobaseID = uuid.Nil.String(), uuid.Nil.String()
			case "missing-binding":
				d.Binding = uuid.Nil.String()
			case "duplicate-binding":
				other := d
				other.ShareLocalProfiles = false
				cfg.DebugDVCChannels["second"] = other
			case "case-conflict":
				cfg.DebugDVCChannels["SAME"] = dvcDebugConfig{Binding: uuid.NewString(), DatabaseID: d.DatabaseID, InfobaseID: d.InfobaseID, Port: d.Port}
			}
			cfg.DebugDVCChannels["same"] = d
			if tc != "missing-local" {
				cfg.DebugHTTPChannels = map[string]httpDebugConfig{"same": local}
			}
			if err := cfg.validateDebugDVCChannels(); (err == nil) != (tc == "valid") {
				t.Fatalf("validation: %v", err)
			}
		})
	}
}

func TestDVCDebugReplies(t *testing.T) {
	result := make(chan debugReply, 2)
	d := dvcDebugger{link: &dvcSession{gen: "current"}, pending: map[string]debugExchange{"one": {result: result}}}
	for _, v := range []string{
		`{"generation":"previous","id":"one","status":200,"body":"stale"}`,
		`{"generation":"current","id":"other","status":200,"body":"foreign"}`,
		`{"generation":"current","id":"one","status":600,"body":"invalid"}`,
		`{"generation":"current","id":"one","error":"bad","body":"extra"}`,
	} {
		if d.receive([]byte(v)) || len(result) != 0 || len(d.pending) != 1 {
			t.Fatal("foreign or malformed reply consumed the pending request")
		}
	}
	reply := []byte(`{"generation":"current","id":"one","status":200,"body":"ok"}`)
	if !d.receive(reply) || d.receive(reply) || len(result) != 1 || (<-result).Body != "ok" {
		t.Fatal("expected exactly one matching reply")
	}
	d.pending["two"] = debugExchange{result: result}
	if !d.receive([]byte(`{"generation":"current","id":"two","error":"private text"}`)) || (<-result).Error != "debug_service_unavailable" {
		t.Fatal("unexpected service diagnostic exposed")
	}
}

func TestDVCDebugAdmission(t *testing.T) {
	for _, variant := range []string{"unknown", "wrong-database", "wrong-binding", "old", "wrong-port", "absent", "bad-number", "unexpected-host"} {
		t.Run(variant, func(t *testing.T) {
			h := testDVCHub(t)
			m := controlHello()
			if variant != "old" {
				m.Caps = append(m.Caps, dvcDebugCap)
			}
			cfg := testDVCConfig(m)
			switch variant {
			case "wrong-database":
				cfg.DatabaseID = strings.Repeat("b", 64)
			case "wrong-binding":
				cfg.Binding = uuid.NewString()
			}
			if variant != "unknown" {
				h.debugConfig = map[string]dvcDebugConfig{m.Channel: cfg}
			}
			settings := defaultSettings()
			settings.DebugDVCChannels = h.debugConfig
			if h.debugConfig != nil {
				settings.RDP = false
				if settings.validateDebugDVCChannels() == nil {
					t.Fatal("accepted without DVC")
				}
				settings.RDP = true
				if err := settings.validateDebugDVCChannels(); err != nil {
					t.Fatal(err)
				}
			}
			w := localDVC(t, h)
			sendDVC(t, w, dHello, m)
			ack := receiveDVC(t, w, dWelcome)
			gen := ack["generation"].(string)
			offered := strings.Contains(fmt.Sprint(ack["caps"]), dvcDebugCap)
			if offered != (variant == "wrong-port" || variant == "bad-number" || variant == "unexpected-host" || variant == "absent") {
				t.Fatal("mismatched capability")
			}
			endpoint := object{"number": 7, "port": 1550}
			switch variant {
			case "bad-number":
				endpoint["number"] = 0
			case "wrong-port":
				endpoint["port"] = 1551
			case "unexpected-host":
				endpoint["host"] = "other"
			}
			bound := object{"generation": gen, "binding_id": m.Binding, "proxy_id": h.proxy}
			if variant != "absent" {
				bound["debug"] = endpoint
			}
			sendDVC(t, w, dBound, bound)
			readyDVC(t, h, w, gen)
			r := h.routes[m.Channel]
			for _, sse := range []bool{false, true} {
				c := formReadClient(t, t.Context(), r, sse)
				list, err := c.ListTools(t.Context(), nil)
				if err != nil || len(list.Tools) != 18 {
					t.Fatal("unexpected DVC tools", err)
				}
				_, err = c.CallTool(t.Context(), &mcp.CallToolParams{Name: "debug_attach", Arguments: object{}})
				if err == nil || !strings.Contains(err.Error(), "unknown tool") {
					t.Fatal("debugger was reachable")
				}
				if catalogCall(t, c, "get_channel_status", object{})["channel"] != m.Channel {
					t.Fatal("lost base route")
				}
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
		})
	}
}

func dvcDebugClient(t *testing.T, r *dvcRoute, sse bool, key string) *mcp.ClientSession {
	t.Helper()
	srv := httptest.NewServer(channelConnector{protected: r.h, local: http.NotFoundHandler()})
	t.Cleanup(srv.Close)
	endpoint := srv.URL + "/mcp?channel=" + r.name
	client := &http.Client{Transport: debugRouteHeaders{r.token, r.binding, key}}
	var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client}
	if sse {
		tr = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: client}
	}
	c, err := mcp.NewClient(&mcp.Implementation{Name: "dvc-debug", Version: "1"}, nil).Connect(t.Context(), tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// Simulate only the terminal's local relay, with a fixed test dbgs. A debug
// call that uses the BSL queue would produce dRequest here and fail the test.
func driveDVCRelay(t *testing.T, w *dvcWire, gen string, d *localDebugger, variant string) <-chan debugBatch {
	done := make(chan struct{})
	batches := make(chan debugBatch, 16)
	go func() {
		defer close(done)
		for {
			kind, b, err := w.read(time.Now().Add(20 * time.Second))
			if err != nil {
				return
			}
			if kind == dClose {
				_ = w.write(dClosed, b)
				return
			}
			if kind == dPing {
				if w.write(dPong, b) != nil {
					return
				}
				continue
			}
			var packet struct {
				Generation string
				Journal    debugBatch
			}
			if kind == dDebugRequest && dvcDecode(b, &packet) == nil && packet.Generation == gen && len(packet.Journal.Events) > 0 {
				select {
				case batches <- packet.Journal:
				default:
					t.Error("unacknowledged journal batches")
					return
				}
				last := packet.Journal.Events[len(packet.Journal.Events)-1]
				if w.send(dDebugResponse, object{"generation": gen, "journal_stream": packet.Journal.Stream, "journal_ack": last.Seq}) != nil {
					return
				}
				continue
			}
			var req struct{ ID, Generation, Cmd, Dbgui, Body string }
			if kind != dDebugRequest || dvcDecode(b, &req) != nil || req.Generation != gen || !dvcUUID(req.ID) {
				t.Error("wrong relay request", kind)
				return
			}
			resp := object{"generation": gen, "id": req.ID}
			if variant == "offline" {
				resp["error"] = "not reflected to client"
			} else {
				if variant == "mismatch" && req.Cmd == "attachDetachDbgTargets" {
					t.Error("attached to another base")
					return
				}
				res, err := d.client.http.Post(d.client.endpoint+"?cmd="+req.Cmd+"&dbgui="+req.Dbgui, "application/xml", strings.NewReader(req.Body))
				if err != nil {
					t.Error(err)
					return
				}
				data, err := io.ReadAll(res.Body)
				res.Body.Close()
				if err != nil {
					t.Error(err)
					return
				}
				resp["status"], resp["body"] = res.StatusCode, string(data)
			}
			if w.send(dDebugResponse, resp) != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { w.pipe.Close(); <-done })
	return batches
}

func TestDVCDebugRelay(t *testing.T) {
	for _, variant := range []string{"store", "store-no-monitor", "no-store", "mismatch", "offline"} {
		t.Run(variant, func(t *testing.T) {
			_, fixture, stops := embeddedFixture(t)
			probe := dbgsSession{client: fixture.client, debugger: uuid.NewString()}
			targets, err := probe.targets(t.Context())
			if err != nil || len(targets) != 1 {
				t.Fatal("fixture", err)
			}
			h := testDVCHub(t)
			m := controlHello()
			m.Caps = append(m.Caps, dvcDebugCap)
			if variant == "store" {
				m.Caps = append(m.Caps, debugJournalCap)
				h.connectMonitor(testDVCMonitor(t, true, map[string]channelInfo{m.Channel: {Connection: "rdp_dvc"}}))
			}
			cfg := testDVCConfig(m)
			if variant != "mismatch" {
				cfg.InfobaseID = targets[0].BaseID
			}
			if variant != "no-store" {
				h.profiles = fixture.profiles
			}
			h.debugConfig = map[string]dvcDebugConfig{m.Channel: cfg}
			w := localDVC(t, h)
			w.debugRelay = true
			sendDVC(t, w, dHello, m)
			ack := receiveDVC(t, w, dWelcome)
			gen := ack["generation"].(string)
			if !strings.Contains(fmt.Sprint(ack["caps"]), dvcDebugCap) {
				t.Fatal("missing capability")
			}
			sendDVC(t, w, dBound, object{"generation": gen, "binding_id": m.Binding, "proxy_id": h.proxy, "debug": object{"port": 1550, "number": 7}})
			readyDVC(t, h, w, gen)
			r := h.routes[m.Channel]
			if strings.Contains(fmt.Sprint(ack["caps"]), debugJournalCap) != (variant == "store") {
				t.Fatal("unexpected journal negotiation")
			}
			batches := driveDVCRelay(t, w, gen, fixture, variant)
			key := uuid.NewString()
			owner := dvcDebugClient(t, r, false, key)
			other := dvcDebugClient(t, r, true, uuid.NewString())
			want := strings.Fields("execute_query get_metadata execute_code_operation get_operation get_operation_by_request_id get_channel_status list_channels execute_code get_event_log get_object_by_link get_link_of_object find_references_to_object get_access_rights get_bsl_syntax_help get_screenshot set_approval_mode close_1c_session restart_1c_session debug_status debug_attach debug_set_breakpoint debug_wait_for_stop debug_get_call_stack debug_get_variables debug_continue debug_clear_breakpoint debug_detach")
			route := "dvc-debug-no-store"
			if h.profiles != nil {
				route = "dvc-debug"
				want = append(want, strings.Fields("debug_measure_start debug_measure_stop debug_measure_results debug_measure_clear debug_measure_list debug_measure_pin debug_measure_delete debug_measure_extend debug_measure_recover debug_measure_compare")...)
			}
			list, err := owner.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			checkDVCFormSchemas(t, r, route, catalogNames(t, list.Tools, want), want)
			view := r.monitorSnapshot(true)
			if view["debug_relay"] != "negotiated" || view["debug_profiles"] != (h.profiles != nil) || strings.Contains(fmt.Sprint(view), cfg.InfobaseID) {
				t.Fatal("incorrect debug diagnostics")
			}
			status := debugSSECall(t, owner, "debug_status", object{}, true)
			if variant == "mismatch" || variant == "offline" {
				if status["available"] != false || strings.Contains(fmt.Sprint(status), "not reflected") {
					t.Fatal("unexpected failure", status)
				}
				debugSSECall(t, other, "debug_attach", object{}, false)
				if catalogCall(t, owner, "get_channel_status", object{})["channel"] != m.Channel {
					t.Fatal("lost base route")
				}
			} else {
				if status["available"] != true {
					t.Fatal(status)
				}
				debugSSECall(t, owner, "debug_attach", object{"dbgs_port": 1551}, false)
				debugSSECall(t, owner, "debug_attach", object{}, true)
				debugSSECall(t, other, "debug_detach", object{}, false)
				if h.profiles == nil {
					if status["profiles_available"] != false {
						t.Fatal(status)
					}
					debugSSECall(t, owner, "debug_detach", object{}, true)
				} else {
					start := debugSSECall(t, owner, "debug_measure_start", object{"timeout_seconds": 30}, true)
					ref := object{"measurement_id": start["measurement_id"]}
					owner.Close()
					debugSSECall(t, other, "debug_measure_recover", ref, false)
					next := dvcDebugClient(t, r, true, key)
					debugSSECall(t, next, "debug_measure_recover", ref, true)
					result := debugSSECall(t, next, "debug_measure_stop", ref, true)
					if result["total_rows"] != float64(1) || stops.Load() != 1 {
						t.Fatal(result)
					}
					debugSSECall(t, next, "debug_measure_clear", ref, true)
					debugSSECall(t, next, "debug_detach", object{}, true)
					debugSSECall(t, next, "debug_measure_results", ref, true)
					debugSSECall(t, other, "debug_measure_results", ref, false)
					debugSSECall(t, other, "debug_measure_delete", ref, false)
				}
				if variant == "store" {
					waitParityHandoff(t, "DVC debug monitor", func() bool {
						log := readMonitor(t, h.monitor.history, "log", nil)
						calls := log["calls"].([]callRecord)
						if len(calls) != 13 {
							return false
						}
						for _, rec := range calls {
							if rec.Job != "" || rec.Operation != "" || !strings.HasPrefix(rec.Tool, "debug_") {
								return false
							}
						}
						for _, secret := range []string{key, cfg.Binding, cfg.InfobaseID, targets[0].ID} {
							if strings.Contains(fmt.Sprint(log), secret) {
								t.Fatal("sensitive debug data in history")
							}
						}
						sum := readMonitor(t, h.monitor.history, "stats", nil)["totals"].(totals)
						// The foreign MCP session's detach is a denial, not a dbgs error.
						return sum.Count == len(calls) && sum.Success == 8 && sum.Errors == 4 && sum.Denied == 1
					})
					received := map[string]debugNotice{}
					timeout := time.After(10 * time.Second)
					for len(received) < 13 {
						select {
						case batch := <-batches:
							for _, notice := range batch.Events {
								if notice.Phase == "finish" {
									received[notice.ID] = notice
								}
							}
						case <-timeout:
							t.Fatal("DVC journal delivery", len(received))
						}
					}
					for _, rec := range readMonitor(t, h.monitor.history, "log", nil)["calls"].([]callRecord) {
						n := received[rec.ID]
						if n.Tool != rec.Tool || n.Outcome != rec.Outcome || n.Start != rec.Start.UnixMilli() {
							t.Fatal("DVC journal mismatch", rec.ID, n)
						}
					}
					monitorBrowser(t, h.monitor, h)("debug")
				}
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
		})
	}
}
