package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func directCodeHello() dvcHello {
	m := formReadHello()
	m.Caps = append(m.Caps, "direct_code_v1")
	return m
}

// A DLL unaware of either extension can pass the new form's local
// flags through in monitor metadata. Only Hello may enable tools.
func TestDVCReportCannotGrantCapabilities(t *testing.T) {
	h := testDVCHub(t)
	h.connectMonitor(testDVCMonitor(t, false, nil))
	m := testHello()
	m.Tools = append(m.Tools, "execute_code")
	m.Caps = append(slices.Clone(m.Caps), "monitor_details")
	w := localDVC(t, h)
	sendDVC(t, w, dHello, m)
	welcome := receiveDVC(t, w, dWelcome)
	if !slices.Contains(welcome["caps"].([]any), any("monitor_details")) {
		t.Fatal("report was not negotiated")
	}
	gen := welcome["generation"].(string)
	sendDVC(t, w, dBound, object{"binding_id": m.Binding, "generation": gen, "proxy_id": h.proxy,
		"details": object{"details_version": 1, "platform_version": "8.3.27.2342", "form_reads_v1": true, "direct_code_v1": true}})
	readyDVC(t, h, w, gen)
	c := clientDVC(t, h, m.Channel)
	list, err := c.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	catalogNames(t, list.Tools, strings.Fields("execute_query get_metadata execute_code_operation get_operation get_operation_by_request_id get_channel_status list_channels"))
	status := catalogCall(t, c, "get_channel_status", object{})
	instance := status["instances"].([]any)[0].(object)
	if instance["platform_version"] != "8.3.27.2342" || instance["form_reads_v1"] != nil || instance["direct_code_v1"] != nil {
		t.Fatal("unexpected report fields")
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
}

func TestDVCDirectCodeNegotiation(t *testing.T) {
	for _, mode := range []string{"old-form", "missing-tool", "missing-schema", "new"} {
		t.Run(mode, func(t *testing.T) {
			h := testDVCHub(t)
			w := localDVC(t, h)
			m := directCodeHello()
			switch mode {
			case "old-form":
				m = formReadHello()
			case "missing-tool":
				m.Tools = slices.DeleteFunc(m.Tools, func(name string) bool { return name == "execute_code" })
			case "missing-schema":
				delete(h.index, "execute_code")
			}
			sendDVC(t, w, dHello, m)
			welcome := receiveDVC(t, w, dWelcome)
			if slices.Contains(welcome["caps"].([]any), any("direct_code_v1")) != (mode == "new") ||
				slices.Contains(welcome["required"].([]any), any("direct_code_v1")) {
				t.Fatal("invalid capability negotiation", welcome)
			}
			gen := welcome["generation"].(string)
			sendDVC(t, w, dBound, object{"binding_id": m.Binding, "generation": gen, "proxy_id": h.proxy})
			r := h.routes[m.Channel]
			reject := func(c *mcp.ClientSession) {
				t.Helper()
				_, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: "execute_code", Arguments: object{"code": "Результат = 42;"}})
				if err == nil || !strings.Contains(err.Error(), "unknown tool") {
					t.Fatal("unnegotiated code accepted", err)
				}
			}
			reject(formReadClient(t, t.Context(), r, false))
			readyDVC(t, h, w, gen)
			c := formReadClient(t, t.Context(), r, false)
			list, err := c.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			names := strings.Fields("execute_query get_metadata execute_code_operation get_operation get_operation_by_request_id get_channel_status list_channels")
			names = append(names, formReadHello().Tools[3:]...)
			if mode == "new" {
				names = append(names, "execute_code")
				tools := catalogNames(t, list.Tools, names)
				def, tool := h.index["execute_code"], tools["execute_code"]
				if !reflect.DeepEqual(catalogObject(t, def.InputSchema), tool.InputSchema) ||
					!reflect.DeepEqual(catalogObject(t, def.OutputSchema), tool.OutputSchema) {
					t.Fatal("direct code schema differs from the local form")
				}
				checkDVCFormSchemas(t, r, "dvc", tools, names)
				// The code flag must not grant session or approval control.
				for _, client := range []*mcp.ClientSession{c, formReadClient(t, t.Context(), r, true)} {
					for name, args := range map[string]object{
						"set_approval_mode": {"mode": "ask"}, "restart_1c_session": {}, "close_1c_session": {},
					} {
						_, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
						if err == nil || !strings.Contains(err.Error(), "unknown tool") {
							t.Fatal("unnegotiated control", name, err)
						}
					}
				}

				// The same binding and catalog must not authorize an SDK
				// session from a previous generation to submit code.
				staleSSE := formReadClient(t, t.Context(), r, true)
				stopped := dvcStopped(r)
				sendDVC(t, w, dClose, object{"generation": gen})
				receiveDVC(t, w, dClosed)
				<-stopped
				*m.Resume, m.Attempt = true, uuid.NewString()
				w = localDVC(t, h)
				gen = boundDVC(t, h, w, m, nil)
				readyDVC(t, h, w, gen)
				for _, stale := range []*mcp.ClientSession{c, staleSSE} {
					if out := catalogCall(t, stale, "execute_code", object{"code": "Результат = 42;"}); out["error"] != "consumer_changed" {
						t.Fatal("stale direct execution", out)
					}
				}
			} else {
				catalogNames(t, list.Tools, names)
				reject(c)
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
			sendDVC(t, w, dClose, object{"generation": gen})
			receiveDVC(t, w, dClosed)
		})
	}
}

// A direct call waits for the executor's body. The wire must still carry a
// durable operation, even when the client did not supply a request key.
func TestDVCDirectCodeDispatch(t *testing.T) {
	const code = "Результат = 40 + 2;"
	for _, protocol := range []string{"stream", "sse"} {
		t.Run(protocol, func(t *testing.T) {
			h := testDVCHub(t)
			if protocol == "sse" {
				h.connectMonitor(testDVCMonitor(t, false, nil))
			}
			m := directCodeHello()
			w := localDVC(t, h)
			gen := boundDVC(t, h, w, m, nil)
			readyDVC(t, h, w, gen)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			c := formReadClient(t, ctx, h.routes[m.Channel], protocol == "sse")
			invalid := []object{
				{}, {"code": "  "}, {"code": code, "execution_context": "other"},
				{"code": code, "request_id": "forged"}, {"code": code, "wait_timeout_ms": 0},
			}
			for _, bad := range invalid {
				if out := catalogCall(t, c, "execute_code", bad); out["success"] != false || !strings.HasPrefix(fmt.Sprint(out["error"]), "invalid_params") {
					t.Fatal("invalid direct parameters", bad, out)
				}
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM operations", 0)
			for i, status := range []string{"succeeded", "rejected", "unknown"} {
				args := object{"code": "  " + code + "  "}
				execution := "server"
				if status == "rejected" {
					execution = "client"
					args["execution_context"] = execution
				}
				done := make(chan error, 1)
				var reply *mcp.CallToolResult
				go func() {
					var err error
					reply, err = c.CallTool(ctx, &mcp.CallToolParams{Name: "execute_code", Arguments: args})
					done <- err
				}()
				req := receiveDVC(t, w, dRequest)
				id := req["operation_id"].(string)
				job := req["job"].(object)
				if job["tool"] != "execute_code" || job["id"] != id || req["origin"] != gen ||
					!reflect.DeepEqual(job["params"], object{"code": code, "execution_context": execution}) {
					t.Fatal("wrong code dispatch", req)
				}
				var key string
				if err := h.j.db.QueryRow("SELECT request_key FROM operations WHERE id=? AND internal_read=0 AND state='queued'", id).Scan(&key); err != nil || !dvcUUID(key) {
					t.Fatal("missing durable key at dispatch", err)
				}
				select {
				case err := <-done:
					t.Fatal("direct call returned before outcome", status, err)
				default:
				}
				event := keyDVC(req)
				event["generation"] = gen
				body := object{"id": id, "success": true, "data": 42, "messages": []string{"ok"}, "execution_ms": 7}
				if status == "rejected" {
					body = object{"id": id, "success": false, "error": "denied", "lifecycle_outcome": "rejected", "rejection_reason": "mode_deny"}
				} else {
					event["state"] = "awaiting_approval"
					sendDVC(t, w, dState, event)
					if status == "succeeded" {
						event["state"] = "running"
						sendDVC(t, w, dState, event)
					}
					delete(event, "state")
				}
				raw, _ := json.Marshal(body)
				event["body"], event["digest"] = body, fmt.Sprintf("%x", sha256.Sum256(raw))
				sendDVC(t, w, dResult, event)
				if status == "unknown" {
					// An executor cannot claim success while awaiting permission.
					if got := receiveDVC(t, w, dError); got["code"] != "reconciliation_required" {
						t.Fatal(got)
					}
				} else {
					if ack := receiveDVC(t, w, dAck); ack["digest"] != event["digest"] || ack["operation_id"] != id {
						t.Fatal("wrong ACK", ack)
					}
					readyDVC(t, h, w, gen)
				}
				if err := <-done; err != nil || reply.IsError {
					t.Fatal("direct SDK response", status, err)
				}
				out := reply.StructuredContent.(object)["result"].(object)
				if out["operation_id"] != id || out["request_id"] != key {
					t.Fatal("wrong operation identity", out)
				}
				if out["success"] != (status == "succeeded") || out["result"] != nil {
					t.Fatal("direct result wrapped or lost", out)
				}
				switch status {
				case "succeeded":
					if out["data"] != float64(42) || !reflect.DeepEqual(out["messages"], []any{"ok"}) ||
						!reflect.DeepEqual(out["diagnostics"], object{"execution_ms": float64(7)}) || out["execution_ms"] != nil {
						t.Fatal("lost execution details", out)
					}
				case "rejected":
					if out["rejection_reason"] != "mode_deny" || out["error"] != "denied" {
						t.Fatal("lost denial", out)
					}
				case "unknown":
					if out["operation_id"] != id || out["request_id"] != key || out["status"] != "unknown" || out["data"] != nil {
						t.Fatal("missing reconciliation keys", out)
					}
				}
				snap := catalogCall(t, c, "get_operation_by_request_id", object{"request_id": key})
				if snap["operation_id"] != id || snap["status"] != status || snap["request_id"] != key || snap["result_available"] != (status != "unknown") {
					t.Fatal("wrong saved outcome", snap)
				}
				replay := catalogCall(t, c, "execute_code_operation", object{"request_id": key, "code": code, "execution_context": execution, "wait_timeout_ms": 0})
				if replay["operation_id"] != id || replay["status"] != status {
					t.Fatal("operation replay refused or reissued", replay)
				}
				dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", i+1)
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NOT NULL", 2)
			if h.monitor != nil {
				q := url.Values{"channel": {m.Channel}, "diagnostics": {"1"}}
				var sample toolSample
				waitParityHandoff(t, "direct code monitor history", func() bool {
					sample = readMonitor(t, h.monitor.history, "stats", q)["diagnostics"].(toolSample)
					retries := sample.Tools["execute_code_operation"]
					return retries != nil && retries.Reused == 3
				})
				direct, lookups := sample.Tools["execute_code"], sample.Tools["get_operation_by_request_id"]
				if direct == nil || direct.Calls != len(invalid)+3 || direct.Dispatched != 3 || direct.Receipts != 2 ||
					direct.Succeeded != 1 || direct.Rejected != 1 || direct.Unknown != 1 || direct.Failed != 0 ||
					lookups == nil || lookups.Lookups != 3 || sample.Tools["execute_code_operation"].Dispatched != 0 {
					t.Fatal("monitor and journal disagree", direct, lookups)
				}
			}
		})
	}
}
