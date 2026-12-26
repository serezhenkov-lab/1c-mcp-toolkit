package main

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestToolMetricsSeparateStatusAndDispatch(t *testing.T) {
	scope := map[string]channelInfo{"a": {}, "hidden": {}}
	h := testHistory(t, scope)
	now := time.Now()
	var events []callEvent
	for i := 0; i < 15; i++ {
		ms := int64(i + 1)
		pair := sampleCall("a", "success", now, &ms)
		pair[0].Tool = "execute_code_operation"
		pair[1].Operation = "private-operation"
		pair[1].OperationState = "unknown"
		switch {
		case i < 2:
			events = append(events, pair[0], callEvent{Channel: "a", ID: pair[0].ID, At: now.Add(time.Millisecond), Stage: "dispatched"}, pair[1])
		case i == 2:
			events = append(events, pair[0], callEvent{Channel: "a", ID: pair[0].ID, At: now, Stage: "reused"}, pair[1])
		default:
			pair[0].Tool = "get_operation"
			events = append(events, pair...)
		}
	}
	if err := h.write(append(events, sampleCall("hidden", "error", now, nil)...)); err != nil {
		t.Fatal(err)
	}
	delete(scope, "hidden")
	if readMonitor(t, h, "stats", nil)["diagnostics"] != nil {
		t.Fatal("unexpected scan")
	}
	params := url.Values{"diagnostics": {"1"}}
	sample := readMonitor(t, h, "stats", params)["diagnostics"].(toolSample)
	a, b := sample.Tools["execute_code_operation"], sample.Tools["get_operation"]
	if sample.Count != 15 || sample.Truncated || a.Calls != 3 || a.MCPSuccess != 3 || a.Dispatched != 2 || a.Unknown != 2 || a.Succeeded != 0 || a.Reused != 1 || b.Lookups != 12 || b.Dispatched != 0 || b.Unknown != 0 || b.MCPSuccess != 12 || *a.MCP.P50 != 2 || *a.MCP.P95 != 3 || a.RoundTrip.P95 != nil {
		t.Fatalf("%+v %+v %+v", sample, a, b)
	}
	raw, err := json.Marshal(sample)
	if err != nil || strings.Contains(string(raw), "private") || strings.Contains(string(raw), events[0].ID) {
		t.Fatal(err, string(raw))
	}
	params.Set("tool", "get_operation")
	if readMonitor(t, h, "stats", params)["diagnostics"].(toolSample).Count != 12 {
		t.Fatal("filter")
	}
	params.Set("channel", "hidden")
	if _, code := h.read(t.Context(), "/ui/stats", params); code != 404 {
		t.Fatal(code)
	}
}

func TestToolMetricsDeliveryAndSampling(t *testing.T) {
	var waiting toolMetrics
	waiting.observe(&callRecord{Times: map[string]time.Time{"dispatched": time.Now()}, OperationState: "running", operationView: operationView{ExecutionOutcome: "unknown", DeliveryStatus: "pending"}})
	if waiting.Pending != 1 || waiting.Unknown != 0 {
		t.Fatal(waiting)
	}
	start := time.Now()
	var s toolMetrics
	r := callRecord{Start: start, Times: map[string]time.Time{"dispatched": start, "received": start.Add(time.Second), "returned": start.Add(time.Millisecond)}, Receipt: "error", operationView: operationView{DeliveryStatus: "summary_only", ExecutionOutcome: "succeeded"}}
	s.observe(&r)
	r.DeliveryStatus = "stored"
	r.ExecutionOutcome = "rejected"
	s.observe(&r)
	r.ExecutionOutcome = "failed"
	s.observe(&r)
	r.Times["conflict"] = start
	s.observe(&r)
	s.RoundTrip.finish()
	if s.Receipts != 4 || s.Late != 4 || s.SummaryOnly != 1 || s.Rejected != 1 || s.Unknown != 1 || s.Failed != 1 || s.Succeeded != 1 || *s.RoundTrip.P95 != 1000 || s.Execution.Count != 0 {
		t.Fatalf("%+v", s)
	}
	h := testHistory(t, map[string]channelInfo{"a": {}})
	var events []callEvent
	for i := 0; i <= observationLimit; i++ {
		pair := sampleCall("a", "success", start.Add(time.Duration(i)), nil)
		if i == 0 {
			pair[0].Tool = "old"
		}
		events = append(events, pair...)
	}
	if err := h.write(events); err != nil {
		t.Fatal(err)
	}
	v := readMonitor(t, h, "stats", url.Values{"diagnostics": {"1"}})["diagnostics"].(toolSample)
	if !v.Truncated || v.Count != observationLimit || len(v.Tools) != 1 || v.Tools["old"] != nil {
		t.Fatal(v)
	}
}
