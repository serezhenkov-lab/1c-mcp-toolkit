package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// One tagged task spans the six directed handoffs. Each untagged status
// check must stay outside that task even on the same authenticated session.
func TestParityStatisticsHandoffs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "calls.sqlite3")
	history := openHistory(path, map[string]channelInfo{}, defaultLimits)
	t.Cleanup(func() { history.close() })
	reg, hub := openUnifiedStand(t, t.TempDir())
	mon := reg.monitor
	mon.history, mon.host = history, "127.0.0.1:6200"
	mon.usePassword, mon.password = true, &monitorPassword{}
	mon.token, mon.expires = valueTestToken, time.Now().Add(time.Hour)
	server := httptest.NewServer(channelConnector{registry: reg, protected: hub, local: receiptHandlers(reg)})
	defer server.Close()
	m := directCodeHello()
	endpoint := server.URL + "/mcp?channel=" + m.Channel
	task := strings.Repeat("ce", 32)
	vote := func(tool, rating string, status int) {
		t.Helper()
		raw, err := json.Marshal(taskFeedback{Task: task, Channel: m.Channel, Tool: tool, Rating: rating})
		if err != nil {
			t.Fatal(err)
		}
		reply := valueResponse(t, mon, valuePost(mon, "feedback", string(raw)), status, task)
		if status == 200 && reply["accepted"] != true {
			t.Fatal("feedback not accepted")
		}
	}
	summary := func() object {
		t.Helper()
		return valueResponse(t, mon, valuePost(mon, "summary", `{"channel":"`+m.Channel+`"}`), 200, task)
	}
	steps := []routeTransport{routeDVC, routeFile, routeHTTP, routeDVC, routeHTTP, routeFile, routeDVC}
	op := parityOperation{key: "one", code: "Результат = 42;", value: "42"}
	const submit = "execute_code_operation"
	sizes := map[string]int{"file": 19, "http": 18, "dvc": 15}
	counts := map[string]int{}
	var hc *http.Client
	for step, via := range steps {
		m.Attempt = uuid.NewString()
		mode := map[routeTransport]string{routeFile: "file", routeHTTP: "http", routeDVC: "dvc"}[via]
		var w *dvcWire
		var generation string
		if via == routeDVC {
			w = localDVC(t, hub)
			generation = boundDVC(t, hub, w, m, nil)
			readyDVC(t, hub, w, generation)
			*m.Resume = true
			if hc == nil {
				hc = &http.Client{Transport: channelMessageClient{hub.routes[m.Channel].token}}
			}
		} else {
			if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, via == routeFile, time.Now()); why != "" {
				t.Fatal(mode, why)
			}
			waitParityHandoff(t, "registered "+mode, reg.lanes[m.Channel].available.Load)
		}
		var transport mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc}
		if step%2 == 1 {
			transport = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: hc}
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "parity-stats", Version: "1"}, nil)
		session, err := client.Connect(t.Context(), transport, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		tools, err := session.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range tools.Tools {
			names = append(names, tool.Name)
		}
		slices.Sort(names)
		if len(names) != sizes[mode] {
			t.Fatal("unexpected catalog", mode, names)
		}
		tagged := func(tool string, args object) object {
			t.Helper()
			reply, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args, Meta: mcp.Meta{taskMetaKey: task}})
			if err != nil || reply.IsError {
				t.Fatal(tool, err)
			}
			return reply.StructuredContent.(object)["result"].(object)
		}
		polls := 3
		if step == 0 {
			polls = 2
			out := tagged(submit, op.params())
			op.id, _ = out["operation_id"].(string)
			if !canonical(op.id) {
				t.Fatal("missing operation")
			}
			req := receiveDVC(t, w, dRequest)
			op.verifyJob(t, req["job"].(object))
			state := keyDVC(req)
			state["generation"], state["state"] = generation, "running"
			sendDVC(t, w, dState, state)
			resultDVC(t, w, generation, req, op.value)
			readyDVC(t, hub, w, generation)
		}
		for i := 0; i < polls; i++ {
			op.verifyReceipt(t, tagged("get_operation", object{"operation_id": op.id}))
		}
		if out := catalogCall(t, session, "get_channel_status", object{}); out["success"] != true {
			t.Fatal("status", mode)
		}
		// Wait for the asynchronous history writer, including the last call.
		counts[mode] += 4
		q := url.Values{"channel": {m.Channel}}
		waitParityHandoff(t, "stats "+mode, func() bool {
			total := readMonitor(t, history, "stats", q)["totals"].(totals)
			return total.Success == 4*(step+1)
		})
		inventory := inventoryFor(t, history, q)
		if inventory.Truncated || len(inventory.Intervals) == 0 {
			t.Fatal("missing inventory")
		}
		current := inventory.Intervals[0]
		if current.Mode != mode || current.Listed == nil || len(current.Tools) != len(names) {
			t.Fatal("wrong published catalog", step, current.Mode, len(current.Tools))
		}
		for i, v := range current.Tools {
			want := 0
			switch v.Name {
			case submit:
				if step == 0 {
					want = 1
				}
			case "get_channel_status":
				want = 1
			case "get_operation":
				want = polls
			}
			if v.Name != names[i] || v.State != "published" || v.Calls == nil || *v.Calls != want {
				t.Fatal("inventory and SDK disagree", step, v.Name, names[i], v.State, v.Calls, want)
			}
		}
		vote("get_channel_status", "helped", 404)
		if step == 0 {
			vote(submit, "helped", 200)
		} else {
			vote(submit, "workaround", 200)
		}
		totals := summary()["total"].(object)
		if totals["tasks"] != float64(1) || totals["rated_tasks"] != float64(1) || totals["coverage"] != float64(1) ||
			totals["linked_calls"] != float64((step+1)*3) || totals["unlinked_calls"] != float64(step+1) {
			t.Fatal("task continuity", step, totals)
		}
		if step == 0 && totals["helped"] != float64(1) || step > 0 && (totals["helped"] != float64(0) || totals["success_with_workaround"] != float64(1)) {
			t.Fatal("replacement lost its original binding", step, totals)
		}
		if via == routeDVC {
			sendDVC(t, w, dClose, object{"generation": generation})
			receiveDVC(t, w, dClosed)
		} else if why := reg.leave(m.Channel, m.Instance, m.Attempt, reg.receipt(m.Channel, m.Instance, m.Attempt), via == routeFile); why != "released" {
			t.Fatal(mode, why)
		}
	}
	for mode, count := range counts {
		stats := readMonitor(t, history, "stats", url.Values{"channel": {m.Channel}, "daily": {"1"}, "mode": {mode}})
		got := stats["totals"].(totals)
		if got.Count != count || got.Success != count || stats["saved"] != count {
			t.Fatal("daily", mode, count, got, stats["saved"])
		}
	}
	report := summary()
	for _, v := range report["versions"].([]any) {
		row := v.(object)
		mode := row["mode"].(string)
		if row["calls"] != float64(counts[mode]) || row["proxy"] != proxyVersion {
			t.Fatal("wrong version group", row)
		}
		delete(counts, mode)
	}
	if len(counts) != 0 || history.gapTime() != nil {
		t.Fatal("missing route or incomplete history")
	}
	var ratings int
	if err := history.db.QueryRow("SELECT count(*) FROM value_ratings").Scan(&ratings); err != nil || ratings != 1 {
		t.Fatal("rating count", ratings, err)
	}
	dispatchCount(t, hub.j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NOT NULL", 1)
	dispatchCount(t, reg.j, "SELECT count(*) FROM operations", 0)
	// Reopen under the same verified binding and retain only the last four
	// cards. The original job and its first seventeen polls are now gone.
	scope := history.allowed()
	history.close()
	limits := defaultLimits
	limits.count = 4
	history = openHistory(path, scope, limits)
	saved := dailyStats(t, history)
	if saved["saved"] != 4 || saved["totals"].(totals).Success != 28 || readMonitor(t, history, "log", nil)["count"] != 4 {
		t.Fatal("incorrect retention after route changes", saved["saved"], saved["totals"])
	}
	restored, status := history.valueReport(t.Context(), valueFilter{Channel: m.Channel})
	if status != 200 {
		t.Fatal("missing task report after restart", status)
	}
	total := restored["total"].(object)
	if total["linked_calls"] != 21 || total["unlinked_calls"] != 7 || total["tasks"] != 1 || total["rated_tasks"] != 1 || total["success_with_workaround"] != 1 {
		t.Fatal("links or rating lost during pruning", total)
	}
	t.Log("7 catalogs, 1 job, 20 linked polls, 7 unlinked status calls, 1 task and 1 replacement rating")
}
