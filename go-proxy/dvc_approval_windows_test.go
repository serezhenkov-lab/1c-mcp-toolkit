package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A modal confirmation in one 1C session must not block a second database.
// Both channels deliberately use the same request_id.
func TestDVCApprovalIsolation(t *testing.T) {
	h := testDVCHub(t)
	monitor := testDVCMonitor(t, true, nil)
	h.connectMonitor(monitor)
	type participant struct {
		w     *dvcWire
		gen   string
		route *dvcRoute
		req   object
	}
	var lanes []participant
	args := func() object {
		return object{"request_id": "shared", "code": "Результат = Вычислить(\"1+2\");", "wait_timeout_ms": json.Number("0")}
	}
	for i, name := range []string{"test-a", "test-b"} {
		m := testHello()
		m.Channel = name
		m.DB = strings.Repeat(string(rune('a'+i)), 64)
		m.Tools = append(m.Tools, "execute_code")
		w := localDVC(t, h)
		gen := boundDVC(t, h, w, m, nil)
		readyDVC(t, h, w, gen)
		r := h.routes[name]
		if got := r.invoke(t.Context(), "execute_code", args()); got["error"] != "tool_unavailable" {
			t.Fatal(got)
		}
		if got := r.invoke(t.Context(), "execute_code_operation", object{"code": "x"}); got["success"] != false {
			t.Fatal(got)
		}
		client := clientDVC(t, h, name)
		reply, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "execute_code_operation", Arguments: args()})
		if err != nil || reply.IsError {
			t.Fatalf("SDK submit failed: %v, %v", err, reply)
		}
		snap := reply.StructuredContent.(object)["result"].(object)
		if snap["status"] != "queued" {
			t.Fatal(snap)
		}
		req := receiveDVC(t, w, dRequest)
		job := req["job"].(object)
		params := job["params"].(object)
		if req["operation_id"] != snap["operation_id"] || job["tool"] != "execute_code" ||
			params["execution_context"] != "server" || params["code"] != args()["code"] || len(params) != 2 {
			t.Fatal(req)
		}
		event := keyDVC(req)
		event["generation"] = gen
		event["state"] = "awaiting_approval"
		sendDVC(t, w, dState, event)
		sendDVC(t, w, dPing, object{"generation": gen, "nonce": m.Instance})
		receiveDVC(t, w, dPong)
		repeat := args()
		repeat["wait_timeout_ms"] = json.Number("1")
		if got := r.invoke(t.Context(), "execute_code_operation", repeat); got["status"] != "awaiting_approval" || got["operation_id"] != snap["operation_id"] {
			t.Fatal(got)
		}
		changed := args()
		changed["code"] = "Результат = 4;"
		if got := r.invoke(t.Context(), "execute_code_operation", changed); got["error"] != "request_conflict" {
			t.Fatal(got)
		}
		lanes = append(lanes, participant{w, gen, r, req})
	}
	if lanes[0].req["operation_id"] == lanes[1].req["operation_id"] {
		t.Fatal("shared operation")
	}
	for _, i := range []int{1, 0} {
		p := lanes[i]
		if got := p.route.invoke(t.Context(), "get_operation", object{"operation_id": lanes[1-i].req["operation_id"]}); got["error"] != "operation_not_found" {
			t.Fatal(got)
		}
		resp := keyDVC(p.req)
		resp["generation"] = p.gen
		body := object{"id": p.req["operation_id"], "success": false, "lifecycle_outcome": "rejected", "rejection_reason": "user_declined"}
		want := "rejected"
		if i == 1 {
			resp["state"] = "running"
			sendDVC(t, p.w, dState, resp)
			delete(resp, "state")
			body = object{"id": p.req["operation_id"], "success": true, "data": 3}
			want = "succeeded"
		}
		raw, _ := json.Marshal(body)
		resp["digest"] = fmt.Sprintf("%x", sha256.Sum256(raw))
		resp["body"] = body
		sendDVC(t, p.w, dResult, resp)
		receiveDVC(t, p.w, dAck)
		readyDVC(t, h, p.w, p.gen)
		if got := p.route.invoke(t.Context(), "execute_code_operation", args()); got["status"] != want || got["operation_id"] != p.req["operation_id"] {
			t.Fatal(got)
		}
		until := time.Now().Add(4 * time.Second)
		for {
			rows := readMonitor(t, monitor.history, "log", url.Values{"channel": {p.route.name}})["calls"].([]callRecord)
			if len(rows) == 1 && rows[0].OperationState == want {
				rec := rows[0]
				if rec.Operation != p.req["operation_id"] || rec.MCP != "success" || i == 0 && (rec.Receipt != "denied" || rec.Reason != "user_declined") {
					t.Fatal(rec)
				}
				break
			}
			if time.Now().After(until) {
				t.Fatalf("missing %s in %v", want, rows)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func TestDVCApprovalNeedsRunning(t *testing.T) {
	h := testDVCHub(t)
	m := testHello()
	m.Tools = append(m.Tools, "execute_code")
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[m.Channel]
	out := r.invoke(t.Context(), "execute_code_operation", object{"request_id": "x", "code": "Результат = 1;", "wait_timeout_ms": json.Number("5")})
	if out["status"] != "queued" {
		t.Fatal(out)
	}
	req := receiveDVC(t, w, dRequest)
	resp := keyDVC(req)
	resp["generation"] = gen
	resp["state"] = "awaiting_approval"
	sendDVC(t, w, dState, resp)
	delete(resp, "state")
	body := object{"id": req["operation_id"], "success": true}
	raw, _ := json.Marshal(body)
	resp["digest"] = fmt.Sprintf("%x", sha256.Sum256(raw))
	resp["body"] = body
	sendDVC(t, w, dResult, resp)
	if got := receiveDVC(t, w, dError); got["code"] != "reconciliation_required" {
		t.Fatal(got)
	}
	if got := r.snapshot(req["operation_id"].(string)); got["result"] != nil {
		t.Fatal(got)
	}
}
