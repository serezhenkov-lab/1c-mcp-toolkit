package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Simulate the terminal independently of the production capability list.
func controlHello() dvcHello {
	m := directCodeHello()
	m.Tools = append(m.Tools, "set_approval_mode", "restart_1c_session", "close_1c_session")
	m.Caps = append(m.Caps, "close_ack", "recovery_v1", "set_approval_mode_v1", "restart_1c_session_v1", "close_1c_session_v1")
	return m
}

// A successful write means the mstsc relay has accepted CLOSED. It may
// still be queued for the terminal. EOF on the local pipe tears down the
// relay, so it must not race that last message.
func TestDVCClosedDelivery(t *testing.T) {
	for _, stop := range []string{"peer", "shutdown", "timeout"} {
		t.Run(stop, func(t *testing.T) {
			h := testDVCHub(t)
			a, b := net.Pipe()
			ctx, cancel := context.WithCancel(t.Context())
			if stop != "shutdown" {
				ctx = context.WithValue(ctx, pluginKey{}, pluginTag{7})
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer a.Close()
				h.serve(ctx, a)
			}()
			t.Cleanup(func() { cancel(); b.Close(); <-done })
			w := &dvcWire{pipe: b, lim: dvcMax}
			m := controlHello()
			gen := boundDVC(t, h, w, m, nil)
			readyDVC(t, h, w, gen)
			sendDVC(t, w, dClose, object{"generation": gen})
			if receiveDVC(t, w, dClosed)["generation"] != gen {
				t.Fatal("wrong generation in CLOSED")
			}
			r := h.routes[m.Channel]
			r.mu.Lock()
			active := r.active != nil || r.ready
			r.mu.Unlock()
			if active {
				t.Fatal("route still admits calls after CLOSED")
			}
			select {
			case <-done:
				t.Fatal("relay closed before the terminal could consume CLOSED")
			case <-time.After(50 * time.Millisecond):
			}
			limit := 750 * time.Millisecond
			switch stop {
			case "peer":
				b.Close()
			case "shutdown":
				cancel()
			case "timeout":
				limit = 3 * time.Second
			}
			select {
			case <-done:
			case <-time.After(limit):
				t.Fatal("relay did not finish on", stop)
			}
		})
	}
}

func TestDVCControlNegotiation(t *testing.T) {
	for _, variant := range []string{"old", "caps-only", "tools-only", "partial", "close_ack", "recovery_v1", "new"} {
		t.Run(variant, func(t *testing.T) {
			h := testDVCHub(t)
			w := localDVC(t, h)
			m := controlHello()
			want := strings.Fields("execute_query get_metadata execute_code_operation get_operation get_operation_by_request_id get_channel_status list_channels execute_code get_event_log get_object_by_link get_link_of_object find_references_to_object get_access_rights get_bsl_syntax_help get_screenshot")
			names := []string{"set_approval_mode", "restart_1c_session", "close_1c_session"}
			switch variant {
			case "old":
				m = directCodeHello()
			case "caps-only":
				m.Tools = directCodeHello().Tools
			case "tools-only":
				m.Caps = directCodeHello().Caps
			case "close_ack", "recovery_v1":
				m.Caps = slices.DeleteFunc(m.Caps, func(c string) bool { return c == variant })
				want = append(want, "set_approval_mode")
			case "partial":
				delete(h.index, "restart_1c_session")
				m.Caps = slices.DeleteFunc(m.Caps, func(c string) bool { return c == "set_approval_mode_v1" })
				want = append(want, "close_1c_session")
			case "new":
				want = append(want, names...)
			}
			sendDVC(t, w, dHello, m)
			welcome := receiveDVC(t, w, dWelcome)
			gen := welcome["generation"].(string)
			sendDVC(t, w, dBound, object{"binding_id": m.Binding, "generation": gen, "proxy_id": h.proxy})
			readyDVC(t, h, w, gen)
			r := h.routes[m.Channel]
			for _, sse := range []bool{false, true} {
				c := formReadClient(t, t.Context(), r, sse)
				list, err := c.ListTools(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				tools := catalogNames(t, list.Tools, want)
				if !sse && variant == "new" {
					checkDVCFormSchemas(t, r, "dvc-controls", tools, want)
				}
				for _, name := range names {
					enabled := slices.Contains(want, name)
					if slices.Contains(welcome["caps"].([]any), any(name+"_v1")) != enabled ||
						slices.Contains(welcome["tools"].([]any), any(name)) != enabled ||
						slices.Contains(welcome["required"].([]any), any(name+"_v1")) {
						t.Fatal(name, welcome)
					}
					if !enabled {
						_, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: object{}})
						if err == nil || !strings.Contains(err.Error(), "unknown tool") {
							t.Fatal(name, err)
						}
						if got := r.invoke(t.Context(), name, object{}); got["error"] != "tool_unavailable" {
							t.Fatal(got)
						}
						continue
					}
					invalid := []object{{"unexpected": nil}, {"request_id": uuid.NewString()}, {"mode": "bad"}}
					if name == "set_approval_mode" {
						invalid = append(invalid, object{}, object{"mode": "ask", "extra": nil}, object{"mode": nil})
					}
					for _, args := range invalid {
						if got := catalogCall(t, c, name, args); got["success"] != false || !strings.HasPrefix(fmt.Sprint(got["error"]), "invalid_params") {
							t.Fatal(name, args, got)
						}
					}
				}
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM operations", 0)
			sendDVC(t, w, dClose, object{"generation": gen})
			receiveDVC(t, w, dClosed)
		})
	}
}

func TestDVCControlIsolation(t *testing.T) {
	h := testDVCHub(t)
	w := localDVC(t, h)
	m := controlHello()
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[m.Channel]
	for _, protocol := range []string{"/mcp?channel=", "/mcp/message?sessionid=old&channel="} {
		req := httptest.NewRequest(http.MethodPost, protocol+m.Channel, strings.NewReader(`{"jsonrpc":"2.0","method":"tools/call","id":1,"params":{"name":"close_1c_session","arguments":{}}}`))
		req.Header.Set("Authorization", "Bearer "+uuid.NewString())
		rec := httptest.NewRecorder()
		if !h.route(m.Channel, rec, req) || rec.Code != http.StatusNotFound {
			t.Fatal("wrong credential fell through", rec.Code)
		}
	}
	old := []*mcp.ClientSession{formReadClient(t, t.Context(), r, false), formReadClient(t, t.Context(), r, true)}
	for _, name := range []string{"set_approval_mode", "close_1c_session", "restart_1c_session"} {
		args := object{}
		if name == "set_approval_mode" {
			args["mode"] = "ask"
		}
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-1*time.Second))
		got := r.invoke(ctx, name, args)
		cancel()
		if got["success"] != false {
			t.Fatal(got)
		}
	}
	stopped := dvcStopped(r)
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
	<-stopped
	*m.Resume, m.Attempt = true, uuid.NewString()
	w = localDVC(t, h)
	gen = boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	for _, c := range old {
		for _, name := range []string{"set_approval_mode", "close_1c_session", "restart_1c_session"} {
			args := object{}
			if name == "set_approval_mode" {
				args["mode"] = "session_allow"
			}
			if got := catalogCall(t, c, name, args); got["error"] != "consumer_changed" {
				t.Fatal(name, got)
			}
		}
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
}

// DVC grants one job at a time. A second SDK connection cannot turn
// a pending prompt into approval or cancel an executing operation.
func TestDVCControlDuringCode(t *testing.T) {
	h := testDVCHub(t)
	w := localDVC(t, h)
	m := controlHello()
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[m.Channel]
	client := formReadClient(t, t.Context(), r, true)
	done := make(chan object, 1)
	go func() { done <- r.invoke(t.Context(), "execute_code", object{"code": "Результат = 42;"}) }()
	req := receiveDVC(t, w, dRequest)
	id := req["operation_id"].(string)
	for _, state := range []string{"awaiting_approval", "running"} {
		event := keyDVC(req)
		event["generation"], event["state"] = gen, state
		sendDVC(t, w, dState, event)
		sendDVC(t, w, dPing, object{"generation": gen, "nonce": uuid.NewString()})
		receiveDVC(t, w, dPong)
		for _, mode := range []string{"session_allow", "deny", "ask"} {
			got := catalogCall(t, client, "set_approval_mode", object{"mode": mode})
			if got["error"] != "channel_busy" || r.snapshot(id)["status"] != state {
				t.Fatal(state, got)
			}
		}
	}
	directRecoveryReceipt(t, w, gen, req, object{"id": id, "success": true, "data": "42"})
	readyDVC(t, h, w, gen)
	if out := <-done; out["data"] != "42" {
		t.Fatal(out)
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 1)
}

func TestDVCControlDispatch(t *testing.T) {
	for _, tc := range []struct {
		protocol string
		monitor  bool
	}{
		{"Streamable HTTP", false}, {"Streamable HTTP", true},
		{"SSE", false}, {"SSE", true},
	} {
		sse := tc.protocol == "SSE"
		for _, name := range []string{"set_approval_mode", "close_1c_session", "restart_1c_session"} {
			t.Run(fmt.Sprintf("%s/sse=%v/monitor=%v", name, sse, tc.monitor), func(t *testing.T) {
				h := testDVCHub(t)
				if tc.monitor {
					h.connectMonitor(testDVCMonitor(t, true, map[string]channelInfo{"test-a": {Connection: "rdp_dvc"}}))
				}
				w := localDVC(t, h)
				m := controlHello()
				gen := boundDVC(t, h, w, m, nil)
				readyDVC(t, h, w, gen)
				r := h.routes[m.Channel]
				c := formReadClient(t, t.Context(), r, sse)
				modes := []string{""}
				previous := "session_allow"
				if name == "set_approval_mode" {
					modes = []string{"deny", "deny", "ask", "session_allow", "ask"}
				}
				for i, mode := range modes {
					args := object{}
					if mode != "" {
						args["mode"] = mode
					}
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					var res *mcp.CallToolResult
					var err error
					done := make(chan struct{})
					go func() {
						defer close(done)
						res, err = c.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
					}()
					req := receiveDVC(t, w, dRequest)
					id := req["operation_id"].(string)
					job := req["job"].(object)
					if job["id"] != id || job["tool"] != name || !reflect.DeepEqual(job["params"], args) || req["origin"] != gen {
						t.Fatal("wrong handler", req)
					}
					event := keyDVC(req)
					event["generation"], event["state"] = gen, "running"
					sendDVC(t, w, dState, event)
					body := object{"success": true, "id": id}
					if mode != "" {
						body["data"] = object{"previous_mode": previous, "mode": mode, "scope": "toolkit_session"}
						previous = mode
					} else {
						body["session_action"], body["action_status"], body["action_outcome"] = name, "accepted", "unknown"
					}
					directRecoveryReceipt(t, w, gen, req, body)
					dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE result IS NOT NULL AND internal_read=0 AND ack_pending=1", 1)
					if mode == "" {
						receiveDVC(t, w, dSynced)
						sendDVC(t, w, dClose, object{"generation": gen})
						receiveDVC(t, w, dClosed)
					} else {
						readyDVC(t, h, w, gen)
					}
					<-done
					if err != nil || res.IsError {
						t.Fatal(res, err)
					}
					got := res.StructuredContent.(object)["result"].(object)
					key, _ := got["request_id"].(string)
					if !dvcUUID(key) || got["operation_id"] != id {
						t.Fatal(got)
					}
					delete(body, "id")
					for k, v := range body {
						if !reflect.DeepEqual(got[k], v) {
							t.Fatal(got, body)
						}
					}
					body["error"] = nil // The public operation snapshot normalizes a missing error.
					for _, snap := range []object{r.invoke(t.Context(), "get_operation", object{"operation_id": id}), r.invoke(t.Context(), "get_operation_by_request_id", object{"request_id": key})} {
						if !reflect.DeepEqual(snap["result"], body) || snap["ack_pending"] == true || snap["operation_id"] != id {
							t.Fatal(snap, body)
						}
					}
					if got := r.invoke(t.Context(), "execute_code_operation", object{"code": "Результат = 0;", "request_id": key}); got["error"] != "request_conflict" {
						t.Fatal(got)
					}
					dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", i+1)
				}
				if tc.monitor {
					waitParityHandoff(t, "control receipts in monitor", func() bool {
						raw := readMonitor(t, h.monitor.history, "log", nil)
						calls := raw["calls"].([]callRecord)
						if len(calls) != len(modes) {
							return false
						}
						for _, record := range calls {
							if record.Tool != name || record.Operation == "" || record.Operation != record.Job ||
								record.Receipt != "success" || record.Transport != tc.protocol || record.MCP != "success" {
								return false
							}
						}
						return readMonitor(t, h.monitor.history, "stats", nil)["totals"].(totals).Count == len(modes)
					})
					monitorBrowser(t, h.monitor, h)(fmt.Sprintf("control %s %d %s", name, len(modes), tc.protocol))
				}
			})
		}
	}
}

func TestDVCControlReceiptFault(t *testing.T) {
	for _, fault := range []string{"storage", "substitution", "before-running", "disconnect-before", "lost-ack"} {
		t.Run(fault, func(t *testing.T) {
			h := testDVCHub(t)
			w := localDVC(t, h)
			m := controlHello()
			gen := boundDVC(t, h, w, m, nil)
			readyDVC(t, h, w, gen)
			r := h.routes[m.Channel]
			stopped := dvcStopped(r)
			done := make(chan object, 1)
			go func() { done <- r.invoke(t.Context(), "close_1c_session", object{}) }()
			req := receiveDVC(t, w, dRequest)
			id := req["operation_id"].(string)
			body := object{"id": id, "success": true, "session_action": "close_1c_session", "action_status": "accepted", "action_outcome": "unknown"}
			if fault != "before-running" {
				event := keyDVC(req)
				event["generation"], event["state"] = gen, "running"
				sendDVC(t, w, dState, event)
			}
			if fault == "storage" {
				_, err := h.j.db.Exec("CREATE TRIGGER forbid_receipt BEFORE UPDATE OF result ON operations BEGIN SELECT RAISE(ABORT,'storage'); END")
				if err != nil {
					t.Fatal(err)
				}
			}
			if fault == "substitution" {
				body["session_action"] = "restart_1c_session"
			}
			if fault != "disconnect-before" {
				wire := keyDVC(req)
				b, _ := json.Marshal(body)
				wire["generation"], wire["digest"], wire["body"] = gen, fmt.Sprintf("%x", sha256.Sum256(b)), body
				sendDVC(t, w, dResult, wire)
				if fault == "lost-ack" {
					// Proxy has committed, terminal has not read the ACK.
					select {
					case out := <-done:
						if out["success"] != true {
							t.Fatal(out)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("no durable result")
					}
				} else if out := receiveDVC(t, w, dError); out["code"] != "reconciliation_required" {
					t.Fatal(out)
				}
			}
			w.pipe.Close()
			<-stopped
			if fault != "lost-ack" {
				if got := <-done; got["success"] != false || got["operation_id"] != id {
					t.Fatal(got)
				}
				dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE result IS NOT NULL", 0)
			}
			if fault == "lost-ack" || fault == "disconnect-before" {
				*m.Resume, m.Attempt = true, uuid.NewString()
				w = localDVC(t, h)
				gen = boundDVC(t, h, w, m, keyDVC(req))
				if v := receiveDVC(t, w, dResume); !reflect.DeepEqual(keyDVC(v), keyDVC(req)) {
					t.Fatal(v)
				}
				directRecoveryReceipt(t, w, gen, req, body)
				readyDVC(t, h, w, gen)
				if got := r.snapshot(id); got["ack_pending"] == true || got["result"].(object)["action_outcome"] != "unknown" {
					t.Fatal(got)
				}
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 1)
		})
	}
}
