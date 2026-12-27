package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValueLateAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "calls.sqlite3")
	scope := map[string]channelInfo{"qa": {}}
	limits := defaultLimits
	limits.count = 1
	h := openHistory(path, scope, limits)
	at := time.Now().UTC().Add(-time.Hour)
	key := strings.Repeat("d", 64)
	pending := unresolvedCall(at, "job", nil)
	for i := range pending {
		pending[i].Channel = "qa"
	}
	pending[0].taskHash = taskDigest(key)
	active := sampleCall("qa", "active", at.Add(time.Minute), nil)
	active[0].taskHash = taskDigest(strings.Repeat("e", 64))
	h.flush(append(pending, active...))
	if code := h.rate(t.Context(), taskFeedback{key, "qa", "execute_query", "workaround"}); code != 200 {
		t.Fatal(code)
	}
	h.close()
	h = openHistory(path, scope, limits)
	defer h.close()
	check := func(unknown, success, workaround int) {
		t.Helper()
		report := readValueForTest(t, h, valueFilter{})["total"].(object)
		checkValueFields(t, report, object{"calls": 2, "tasks": 2, "unknown": unknown, "success": success, "rated_tasks": 1, "workaround": 1, "success_with_workaround": workaround, "linked_calls": 2})
	}
	check(2, 0, 0)
	late := callEvent{Channel: "qa", Stage: "received", At: at.Add(time.Minute), Receipt: "success", Job: "job", Session: "session"}
	h.flush([]callEvent{late, late})
	check(1, 1, 1)
	if dailyStats(t, h)["saved"] != 1 {
		t.Fatal("recreated card")
	}
}

func TestValueRetention(t *testing.T) {
	h := testHistory(t, map[string]channelInfo{"qa": {}})
	today := time.Now().UTC().Truncate(24 * time.Hour)
	key := strings.Repeat("d", 64)
	rating := taskFeedback{key, "qa", "execute_query", "helped"}
	old := sampleCall("qa", "success", today.AddDate(0, 0, -29), nil)
	old[0].taskHash = taskDigest(key)
	h.flush(old)
	if v := h.rate(t.Context(), rating); v != 200 {
		t.Fatal(v)
	}
	trim := func(now time.Time, pressure bool) {
		t.Helper()
		tx, err := h.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if changed, err := trimValue(tx, now, true, pressure); err != nil || !changed {
			t.Fatal(changed, err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	count := func(want int, reason string) {
		t.Helper()
		var links, ratings int
		var got string
		if err := h.db.QueryRow("SELECT (SELECT count(*) FROM value_calls),(SELECT count(*) FROM value_ratings),reason FROM value_meta").Scan(&links, &ratings, &got); err != nil || links != want || ratings != 0 || got != reason {
			t.Fatal(links, ratings, got, err)
		}
	}
	trim(today.AddDate(0, 0, 1), false)
	count(0, "value_age")
	if v := h.rate(t.Context(), rating); v != 404 {
		t.Fatal(v)
	}
	// Seed the exact link boundary in one statement. Cards are irrelevant.
	h.flush(sampleCall("qa", "error", today, nil))
	if _, err := h.db.Exec(`WITH RECURSIVE s(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM s WHERE i<?)
 INSERT INTO value_calls(call_id,task,daily_id) SELECT 'c'||i,'t'||i,(SELECT id FROM daily WHERE outcome='error') FROM s`, maxValueCalls); err != nil {
		t.Fatal(err)
	}
	trim(today, false)
	count(maxValueCalls, "value_limit")
	trim(today, true)
	count(maxValueCalls-128, "storage_pressure")
	if dailyStats(t, h)["totals"].(totals).Count != 2 {
		t.Fatal("cleanup changed daily totals")
	}
}
