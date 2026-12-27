package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func readValueForTest(t *testing.T, h *callHistory, filter valueFilter) object {
	t.Helper()
	r, status := h.valueReport(t.Context(), filter)
	if status != 200 {
		t.Fatalf("report status %d", status)
	}
	return r
}

func checkValueFields(t *testing.T, actual, want object) {
	t.Helper()
	for key, expected := range want {
		if got, ok := actual[key]; !ok || !reflect.DeepEqual(got, expected) {
			t.Fatalf("%s = %v, want %v in %v", key, got, expected, actual)
		}
	}
}

// One task starts an operation and polls for it across midnight, two
// channels and two projects. No summation of per-day distinct counts.
func TestValueReportPolling(t *testing.T) {
	const start, poll = "execute_code_operation", "get_operation"
	h := testHistory(t, map[string]channelInfo{
		"private-file": {Project: "private-project-a"},
		"private-dvc":  {Project: "private-project-b"},
	})
	midnight := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	day1 := midnight.Add(-time.Hour)
	run := sampleCall("private-file", "success", day1, nil)
	run[0].Tool = start
	events := []callEvent{
		inventoryEvent("private-file", day1, "file", "26.D26.P06", start, poll),
		inventoryEvent("private-dvc", midnight, "dvc", "26.D26.P07", poll),
	}
	events[1].catalog.EPF = "26.D26.P05"
	events = append(events, run...)
	for i := -10; i < 10; i++ {
		channel := "private-file"
		if i >= 0 {
			channel = "private-dvc"
		}
		call := sampleCall(channel, "success", midnight.Add(time.Duration(i)*time.Second), nil)
		call[0].Tool = poll
		events = append(events, call...)
	}
	task := strings.Repeat("a", 64)
	for i := range events {
		if events[i].Stage == "started" {
			events[i].taskHash = taskDigest(task)
		}
	}
	h.flush(events)
	for _, vote := range []struct{ channel, rating string }{
		{"private-file", "helped"}, {"private-dvc", "missing"}, {"private-dvc", "workaround"}, {"private-dvc", "workaround"},
	} {
		if status := h.rate(t.Context(), taskFeedback{Task: task, Channel: vote.channel, Tool: poll, Rating: vote.rating}); status != 200 {
			t.Fatal("feedback status", status)
		}
	}
	if _, err := h.db.Exec(`UPDATE calls SET record=json_set(CAST(record AS TEXT),'$.private','private-text')`); err != nil {
		t.Fatal(err)
	}
	r := readValueForTest(t, h, valueFilter{})
	checkValueFields(t, r["total"].(object), object{
		"calls": 21, "linked_calls": 21, "unlinked_calls": 0, "tasks": 1, "projects": 2, "rated_tasks": 1,
		"coverage": 1.0, "helped": 1, "missing": 0, "workaround": 1, "success_with_workaround": 1,
	})
	tools := r["tools"].(object)
	checkValueFields(t, tools[start].(object), object{"calls": 1, "tasks": 1, "coverage": 0.0, "rated_tasks": 0})
	checkValueFields(t, tools[poll].(object), object{"calls": 20, "tasks": 1, "projects": 2, "coverage": 1.0})
	projects := r["projects"].(object)
	checkValueFields(t, projects["p1"].(object), object{"calls": 11, "tasks": 1, "helped": 1, "workaround": 0})
	checkValueFields(t, projects["p2"].(object), object{"calls": 10, "tasks": 1, "helped": 0, "workaround": 1})
	checkValueFields(t, r, object{
		"versions": []object{
			{"mode": "dvc", "proxy": "0.2.0", "build": "26.D26.P07", "epf": "26.D26.P05", "calls": 10},
			{"mode": "file", "proxy": "0.2.0", "build": "26.D26.P06", "epf": "", "calls": 11},
		},
		"findings": []object{{"tool": start, "action": "no_feedback"}, {"tool": poll, "action": "review_workaround"}, {"tool": poll, "action": "helped"}},
	})
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-", task, taskDigest(task), run[0].ID} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("private identifier in summary")
		}
	}
	first := valueFilter{To: midnight.Format(time.DateOnly), Tool: poll, Project: "private-project-a"}
	checkValueFields(t, readValueForTest(t, h, first)["total"].(object), object{"calls": 10, "helped": 1, "workaround": 0})
	second := valueFilter{From: midnight.Format(time.DateOnly), Channel: "private-dvc"}
	checkValueFields(t, readValueForTest(t, h, second)["total"].(object), object{"calls": 10, "helped": 0, "workaround": 1})
	if _, err := h.db.Exec("DELETE FROM calls"); err != nil {
		t.Fatal(err)
	}
	checkValueFields(t, readValueForTest(t, h, valueFilter{}), r)
}

func TestValueReportScopeAndPartialRatings(t *testing.T) {
	const name, primary, linked = "qa", "primary", "dvc:private"
	info := channelInfo{historyKey: primary, linkedKey: linked}
	h := testHistory(t, map[string]channelInfo{name: info, "hidden": {}})
	taskA, taskB, taskC := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	for _, row := range []struct{ channel, key, state, task, rating string }{
		{name, primary, "success", taskA, ""},
		{name, linked, "error", taskA, "workaround"},
		{name, primary, "active", taskB, "helped"},
		{name, primary, "error", taskC, "missing"},
		{name, primary, "success", "", ""},
		{name, primary, "denied", "", ""},
		{name, primary, "cancelled", "", ""},
		{name, primary, "unknown", "", ""},
		{"hidden", "hidden", "success", taskA, "helped"},
	} {
		events := sampleCall(row.channel, row.state, time.Now(), nil)
		events[0].taskHash = taskDigest(row.task)
		for i := range events {
			events[i].sourceKey = row.key
		}
		h.flush(events)
		// Include an existing rating for an active invocation. Only a
		// completed invocation in the same binding can make it visible.
		if row.rating != "" {
			if _, err := h.db.Exec("INSERT INTO value_ratings(task,channel,tool,rating) VALUES(?,?,'execute_query',?)", taskDigest(row.task), row.key, row.rating); err != nil {
				t.Fatal(err)
			}
		}
	}
	scope := map[string]channelInfo{name: info, "hidden": {obsolete: true}}
	h.extra.Store(&scope)
	for _, channel := range []string{"hidden", primary, linked, "other"} {
		if r, code := h.valueReport(t.Context(), valueFilter{Channel: channel}); code != 404 || r != nil {
			t.Fatal(channel, code, r)
		}
	}
	q := valueFilter{Project: "~"}
	r := readValueForTest(t, h, q)
	checkValueFields(t, r["total"].(object), object{
		"calls": 8, "tasks": 3, "projects": 0, "linked_calls": 4, "unlinked_calls": 4,
		"success": 2, "errors": 2, "denied": 1, "cancelled": 1, "active": 1, "unknown": 1,
		"rated_tasks": 2, "coverage": 2.0 / 3.0, "helped": 0, "missing": 1, "workaround": 1, "success_with_workaround": 0,
	})
	checkValueFields(t, r["projects"].(object)["unknown"].(object), object{"calls": 8})
	limited := map[string]channelInfo{name: {historyKey: primary}}
	h.extra.Store(&limited)
	checkValueFields(t, readValueForTest(t, h, q)["total"].(object), object{"calls": 7, "workaround": 0, "rated_tasks": 1})
	empty := map[string]channelInfo{}
	h.extra.Store(&empty)
	checkValueFields(t, readValueForTest(t, h, q)["total"].(object), object{"calls": 0, "tasks": 0, "coverage": nil})
}

func TestValueReportWithoutTask(t *testing.T) {
	h := testHistory(t, map[string]channelInfo{"a": {}})
	today := time.Now().UTC().Truncate(24 * time.Hour)
	h.flush(sampleCall("a", "success", today, nil))
	r := readValueForTest(t, h, valueFilter{})
	checkValueFields(t, r, object{
		"from": today.AddDate(0, 0, -29).Format(time.DateOnly), "to": today.AddDate(0, 0, 1).Format(time.DateOnly),
		"incomplete_day": true, "partial": true, "reason": "before_collection",
	})
	checkValueFields(t, r["total"].(object), object{"calls": 1, "unlinked_calls": 1, "tasks": 0, "rated_tasks": 0, "coverage": nil})
	for _, bad := range []valueFilter{
		{From: "2026-02-29"}, {To: "2026-01-01T00:00:00Z"}, {From: "2026-02-01", To: "2026-02-01"},
		{From: "2026-02-01", To: "2026-01-31"}, {From: "1969-12-31"}, {To: "2300-01-01"},
	} {
		if _, status := h.valueReport(t.Context(), bad); status != 400 {
			t.Fatal(bad, status)
		}
	}
	if _, err := h.db.Exec("UPDATE daily_meta SET reason='daily_limit',gap=?", today.UnixNano()); err != nil {
		t.Fatal(err)
	}
	checkValueFields(t, readValueForTest(t, h, valueFilter{}), object{"partial": true, "reason": "daily_limit"})
	if _, err := h.db.Exec("UPDATE value_meta SET reason='value_limit',gap=?", today.Add(time.Nanosecond).UnixNano()); err != nil {
		t.Fatal(err)
	}
	checkValueFields(t, readValueForTest(t, h, valueFilter{}), object{"partial": true, "reason": "value_limit"})
	h.markGap()
	checkValueFields(t, readValueForTest(t, h, valueFilter{}), object{"partial": true, "reason": "history_gap"})
}
