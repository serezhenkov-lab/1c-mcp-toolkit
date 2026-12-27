package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func waitParityHandoff(t *testing.T, what string, ready func() bool) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		if ready() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for", what)
}

type parityOperation struct{ key, id, code, value string }

func (op parityOperation) params() object {
	return object{"request_id": op.key, "execution_context": "server", "code": op.code, "wait_timeout_ms": 0}
}

func (op parityOperation) verifyJob(t *testing.T, job object) {
	t.Helper()
	params, _ := job["params"].(object)
	if job["id"] != op.id || job["tool"] != "execute_code" || params["code"] != op.code || params["execution_context"] != "server" {
		t.Fatal("wrong delivery", job)
	}
}

func (op parityOperation) verifyReceipt(t *testing.T, out object) {
	t.Helper()
	result, _ := out["result"].(object)
	if out["operation_id"] != op.id || out["request_id"] != op.key || out["status"] != "succeeded" ||
		out["success"] != true || out["result_available"] != true || out["execution_outcome"] != "succeeded" ||
		!reflect.DeepEqual(result["data"], []any{object{"Ответ": op.value}}) {
		t.Fatal("missing or changed operation", op.key, out)
	}
}

// Only the executor is simulated. Submit via the public MCP transport and
// answer the actual HTTP poll, published request file or DVC request frame.
func (op parityOperation) completeLocal(t *testing.T, reg *channelRegistry, m dvcHello, handler http.Handler) {
	t.Helper()
	l := reg.lanes[m.Channel]
	result := object{"id": op.id, "success": true, "data": []object{{"Ответ": op.value}}}
	if l.fileChannel {
		job, err := readObject(waitRequest(t, l, op.id), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		op.verifyJob(t, job)
		markClaim(t, l, op.id)
		if err := publish(filepath.Join(l.directory, op.id+".response.json"), result); err != nil {
			t.Fatal(err)
		}
	} else {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		poll := httptest.NewRequestWithContext(ctx, "GET", "/1c/poll?channel="+m.Channel+"&request_state_version=1", nil)
		poll.Header.Set("X-Toolkit-Instance", m.Instance)
		poll.Header.Set("X-Toolkit-Attempt", m.Attempt)
		poll.Header.Set("X-Toolkit-Database", m.DB)
		poll.Header.Set("X-Toolkit-Result-Lease", "1")
		poll.Header.Set("X-Toolkit-Result-Receipt", "1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, poll)
		var job object
		lease := rec.Header().Get("X-Toolkit-Lease")
		if rec.Code != 200 || !canonical(lease) || json.Unmarshal(rec.Body.Bytes(), &job) != nil || job["result_receipt_version"] != float64(1) {
			t.Fatal("invalid HTTP delivery", rec.Code)
		}
		op.verifyJob(t, job)
		raw, _ := json.Marshal(result)
		receiptPost(t, handler, m.Channel, lease, string(raw), 200)
	}
	waitParityHandoff(t, "local receipt and cleanup", func() bool {
		l.mutex.Lock()
		idle := l.active == nil && l.queuedLocked() == 0 && len(l.slot) == 0
		l.mutex.Unlock()
		return idle && !reg.hasUnresolvedDelivery(m.Channel)
	})
}

// Exercise every directed edge on one database, address and credential.
// Keep the original keys across the entire walk. Each transport originates
// exactly one operation, including a key reused on all six transitions.
func TestParityOperationHandoffs(t *testing.T) {
	t.Run("streamable-first", func(t *testing.T) { testParityWalk(t, 1, false) })
	t.Run("sse-first", func(t *testing.T) { testParityWalk(t, 0, false) })
	t.Run("direct-streamable", func(t *testing.T) { testParityWalk(t, 1, true) })
	t.Run("direct-sse", func(t *testing.T) { testParityWalk(t, 0, true) })
}

func testParityWalk(t *testing.T, sseIndex int, direct bool) {
	history := testHistory(t, map[string]channelInfo{})
	reg, h := openUnifiedStand(t, t.TempDir())
	reg.monitor.history = history
	m := testHello()
	m.Tools = append(m.Tools, "execute_code")
	if direct {
		m = directCodeHello()
	}
	handler := channelConnector{registry: reg, protected: h, local: receiptHandlers(reg)}
	backend := httptest.NewServer(handler)
	defer backend.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	endpoint := backend.URL + "/mcp?channel=" + m.Channel
	var httpClient *http.Client
	var previous []*mcp.ClientSession
	var operations []parityOperation
	var lookups int
	issued := map[routeTransport]int{}
	for step, via := range []routeTransport{routeDVC, routeHTTP, routeFile, routeDVC, routeFile, routeHTTP, routeDVC} {
		transport := map[routeTransport]string{routeHTTP: "http", routeFile: "file", routeDVC: "rdp_dvc"}[via]
		m.Attempt = uuid.NewString()
		var wire *dvcWire
		var generation string
		if via == routeDVC {
			wire = localDVC(t, h)
			generation = boundDVC(t, h, wire, m, nil)
			readyDVC(t, h, wire, generation)
			if httpClient == nil {
				httpClient = &http.Client{Transport: channelMessageClient{h.routes[m.Channel].token}}
			}
			*m.Resume = true
		} else {
			if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, via == routeFile, time.Now()); why != "" {
				t.Fatal(transport, why)
			}
			waitParityHandoff(t, "registered "+transport, reg.lanes[m.Channel].available.Load)
		}
		if _, why := reg.bind(m.Channel, strings.Repeat("b", 64), uuid.NewString(), uuid.NewString(), via == routeFile, time.Now()); why == "" {
			t.Fatal("foreign database acquired the channel", transport)
		}
		for i, session := range previous {
			// A fresh key would be executable if an old SDK session crossed
			// the route boundary. A synchronous rejection is valid on HTTP.
			stale, stop := context.WithTimeout(ctx, 3*time.Second)
			args := parityOperation{key: uuid.NewString(), code: "Результат = 0;"}.params()
			res, err := session.CallTool(stale, &mcp.CallToolParams{Name: "execute_code_operation", Arguments: args})
			timedOut := stale.Err() != nil
			stop()
			if timedOut || i == sseIndex && (err != nil || res.IsError) ||
				err == nil && !res.IsError && res.StructuredContent.(object)["result"].(object)["error"] != "consumer_changed" {
				t.Fatal("stale MCP session", transport, i, err, res)
			}
			session.Close()
		}
		previous = nil
		var protocols [2]mcp.Transport
		protocols[sseIndex] = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: httpClient}
		protocols[1-sseIndex] = &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: httpClient}
		for i, tr := range protocols {
			client := mcp.NewClient(&mcp.Implementation{Name: "parity", Version: "1"}, nil)
			session, err := client.Connect(ctx, tr, nil)
			if err != nil {
				t.Fatal(transport, err)
			}
			defer session.Close()
			previous = append(previous, session)
			if out := catalogCall(t, session, "get_channel_status", object{}); out["transport"] != transport {
				t.Fatal(transport, out)
			}
			if issued[via] == 0 && i == 0 {
				op := parityOperation{key: "once-" + transport, value: transport, code: "Результат = \"" + transport + "\";"}
				var done chan error
				var reply *mcp.CallToolResult
				if via == routeDVC && direct {
					done = make(chan error, 1)
					go func() {
						var err error
						reply, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "execute_code", Arguments: object{"code": op.code}})
						done <- err
					}()
				} else {
					start := catalogCall(t, session, "execute_code_operation", op.params())
					if op.id, _ = start["operation_id"].(string); !canonical(op.id) {
						t.Fatal("submission refused", transport, start)
					}
				}
				if via == routeDVC {
					req := receiveDVC(t, wire, dRequest)
					if direct {
						op.id = req["operation_id"].(string)
					}
					op.verifyJob(t, req["job"].(object))
					event := keyDVC(req)
					event["generation"], event["state"] = generation, "running"
					sendDVC(t, wire, dState, event)
					resultDVC(t, wire, generation, req, op.value)
					readyDVC(t, h, wire, generation)
					if direct {
						if err := <-done; err != nil || reply.IsError {
							t.Fatal("direct SDK response", err)
						}
						out := reply.StructuredContent.(object)["result"].(object)
						op.key, _ = out["request_id"].(string)
						if !dvcUUID(op.key) || out["operation_id"] != op.id || out["success"] != true {
							t.Fatal("missing direct receipt")
						}
					}
				} else {
					op.completeLocal(t, reg, m, handler)
				}
				issued[via]++
				operations = append(operations, op)
			}
			for _, op := range operations {
				op.verifyReceipt(t, catalogCall(t, session, "get_operation", object{"operation_id": op.id}))
				op.verifyReceipt(t, catalogCall(t, session, requestLookupName, object{"request_id": op.key}))
				lookups++
				op.verifyReceipt(t, catalogCall(t, session, "execute_code_operation", op.params()))
				conflict := op.params()
				conflict["code"] = "Результат = 0;"
				if out := catalogCall(t, session, "execute_code_operation", conflict); out["error"] != "request_conflict" || out["operation_id"] != nil {
					t.Fatal("key conflict", transport, out)
				}
			}
		}
		dispatchCount(t, reg.j, "SELECT count(*) FROM operations", issued[routeHTTP]+issued[routeFile])
		dispatchCount(t, reg.j, "SELECT count(*) FROM http_result_ack WHERE body_digest IS NOT NULL", issued[routeHTTP])
		dispatchCount(t, reg.j, "SELECT count(*) FROM file_dispatch", issued[routeFile])
		dispatchCount(t, h.j, "SELECT count(*) FROM operations", issued[routeDVC])
		dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", issued[routeDVC])
		t.Logf("step %d %s: %d operations, %d key lookups, deliveries HTTP=%d file=%d DVC=%d",
			step, transport, len(operations), lookups, issued[routeHTTP], issued[routeFile], issued[routeDVC])
		if via == routeDVC {
			sendDVC(t, wire, dClose, object{"generation": generation})
			receiveDVC(t, wire, dClosed)
		} else if why := reg.leave(m.Channel, m.Instance, m.Attempt, reg.receipt(m.Channel, m.Instance, m.Attempt), via == routeFile); why != "released" {
			t.Fatal(transport, why)
		}
	}
	submissions := len(operations)
	if direct {
		submissions--
	}
	q := url.Values{"channel": {m.Channel}, "diagnostics": {"1"}}
	waitParityHandoff(t, "monitor history", func() bool {
		tool := readMonitor(t, history, "stats", q)["groups"].(map[string]map[string]*totals)["tool"]["execute_code_operation"]
		return tool != nil && tool.Count >= 2*lookups+submissions && tool.Active == 0
	})
	for _, daily := range []string{"", "1"} {
		q.Set("daily", daily)
		stats := readMonitor(t, history, "stats", q)
		tools := stats["groups"].(map[string]map[string]*totals)["tool"]
		for _, name := range []string{"get_operation", requestLookupName} {
			if counts := tools[name]; counts == nil || counts.Count != lookups || counts.Success != lookups || history.gapTime() != nil {
				t.Fatal("MCP and monitor disagree", daily, name, counts, lookups)
			}
		}
		if counts := tools["execute_code_operation"]; counts == nil || counts.Success != lookups+submissions || counts.Errors != lookups {
			t.Fatal("submission and conflict counts", daily, counts)
		}
		if direct && (tools["execute_code"] == nil || tools["execute_code"].Success != 1) {
			t.Fatal("direct call count", daily, tools["execute_code"])
		}
		if daily == "" {
			sample := stats["diagnostics"].(toolSample)
			metrics := sample.Tools["execute_code_operation"]
			if sample.Truncated || metrics == nil || metrics.Dispatched != submissions || metrics.Receipts != submissions ||
				metrics.Succeeded != submissions || metrics.Reused != lookups {
				t.Fatal("monitor dispatch evidence", metrics)
			}
			if direct {
				code := sample.Tools["execute_code"]
				if code == nil || code.Dispatched != 1 || code.Receipts != 1 || code.Succeeded != 1 {
					t.Fatal("direct dispatch evidence", code)
				}
			}
			t.Logf("monitor: %d submissions, %d replays, %d key conflicts", len(operations), metrics.Reused, lookups)
		}
	}
}
