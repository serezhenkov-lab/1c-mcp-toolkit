package main

import (
	"encoding/json"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// One archived card, two projects, a verified file/DVC link, and an
// inaccessible channel. The visible label changes after collection.
func TestDailyReportDrilldown(t *testing.T) {
	const linked = "dvc:private-key"
	scope := map[string]channelInfo{"a": {Project: "first", linkedKey: linked}, "b": {}, "hidden": {Project: "secret-project"}}
	h := testHistory(t, scope)
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(-48 * time.Hour)
	file := inventoryEvent("a", start, "file", "26.D26.P06", "execute_query")
	file.catalog.EPF = "26.D26.P05"
	events := []callEvent{file}
	for i := 0; i < 30; i++ {
		ms := int64(100)
		events = append(events, sampleCall("a", "success", start.Add(time.Duration(i)*time.Second), &ms)...)
	}
	removed := events[1].ID
	midnight := start.Add(24 * time.Hour)
	dvc := inventoryEvent("a", midnight, "dvc", "26.D26.P07", "get_metadata")
	dvc.sourceKey = linked
	events = append(events, dvc)
	ms := int64(300)
	failure := sampleCall("a", "error", midnight, &ms)
	for idx := range failure {
		failure[idx].sourceKey = linked
	}
	failure[0].Tool = "get_metadata"
	events = append(events, failure...)
	events = append(events, sampleCall("b", "success", midnight, nil)...)
	events = append(events, sampleCall("hidden", "error", midnight, &ms)...)
	if err := h.write(events); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("DELETE FROM calls WHERE id=?", removed); err != nil {
		t.Fatal(err)
	}

	now := map[string]channelInfo{"a": {Project: "renamed", linkedKey: linked}, "b": {}}
	h.extra.Store(&now)
	q := url.Values{"daily": {"1"}}
	stats := readMonitor(t, h, "stats", q)
	raw, _ := json.Marshal(stats)
	for _, private := range []string{"secret-project", "hidden", linked, "renamed"} {
		if strings.Contains(string(raw), private) {
			t.Fatal(private, "exposed in daily report")
		}
	}
	all := stats["totals"].(totals)
	if all.Count != 32 || all.Success != 31 || all.Errors != 1 || all.Measured != 31 || all.Milliseconds != 3300 || stats["saved"] != 31 {
		t.Fatal(stats)
	}
	if n := readMonitor(t, h, "stats", nil)["totals"].(totals).Count; n != 31 {
		t.Fatal("journal count", n)
	}
	version := stats["version"].(string)
	by := stats["groups"].(map[string]map[string]*totals)
	saved := stats["saved_groups"].(map[string]map[string]int)
	for key, value := range map[string]string{"project": "first", "channel": "a", "tool": "get_metadata", "mode": "dvc", "proxy": "0.2.0", "build": "26.D26.P07", "epf": "26.D26.P05", "day": midnight.Format(time.DateOnly), "outcome": "error"} {
		if by[key][value] == nil {
			t.Fatalf("missing group %s %s", key, value)
		}
		totalCards, totalCount := 0, 0
		for label, group := range by[key] {
			filter := url.Values{"daily": {"1"}, "version": {version}}
			if key == "day" {
				day, err := time.Parse(time.DateOnly, label)
				if err != nil {
					t.Fatal(err)
				}
				filter.Set("from", day.Format(time.RFC3339))
				filter.Set("to", day.Add(24*time.Hour).Format(time.RFC3339))
			} else {
				filter.Set(key, label)
			}
			filtered := readMonitor(t, h, "stats", filter)
			n := saved[key][label]
			if *group != filtered["totals"].(totals) || n != filtered["saved"] {
				t.Fatal(key, label, filtered)
			}
			totalCards += n
			totalCount += group.Count
			seen := map[string]bool{}
			for page := 0; page*25 < n; page++ {
				filter.Set("page", strconv.Itoa(page))
				log := readMonitor(t, h, "log", filter)
				if log["count"] != n || log["saved"] != n || log["version"] != version {
					t.Fatal(key, label, log)
				}
				for _, row := range log["calls"].([]callRecord) {
					if seen[row.ID] || row.ID == removed || row.Channel == "hidden" {
						t.Fatal(key, label, row)
					}
					seen[row.ID] = true
				}
			}
			if len(seen) != n {
				t.Fatal(key, label, len(seen), n)
			}
		}
		if totalCards != 31 || totalCount != 32 {
			t.Fatal(key, totalCards, totalCount)
		}
	}
	q.Set("measured", "1")
	measured := readMonitor(t, h, "stats", q)
	if measured["totals"].(totals).Count != 31 || measured["saved"] != 30 || readMonitor(t, h, "log", q)["count"] != 30 {
		t.Fatal(measured)
	}
	q.Del("measured")
	q.Set("channel", "hidden")
	for _, path := range []string{"/ui/stats", "/ui/log"} {
		if _, status := h.read(t.Context(), path, q); status != 404 {
			t.Fatal(path, status)
		}
	}
	q.Del("channel")
	assertStale := func(version string) {
		t.Helper()
		filter := url.Values{"daily": {"1"}, "version": {version}}
		for _, path := range []string{"/ui/stats", "/ui/log"} {
			if _, status := h.read(t.Context(), path, filter); status != 409 {
				t.Fatal(path, status)
			}
		}
	}
	// Scope changes are published independently of the history writer.
	journalVersion := readMonitor(t, h, "log", nil)["version"]
	for _, rebound := range []map[string]channelInfo{
		{"a": {linkedKey: "dvc:new"}, "b": {}},
		{"a": {historyKey: "file:new", linkedKey: linked}, "b": {}},
		{"renamed": {historyKey: "a", linkedKey: linked}, "b": {}},
		{"a": {historyKey: linked, linkedKey: "a"}, "b": {}},
	} {
		h.extra.Store(&rebound)
		assertStale(version)
	}
	limited := map[string]channelInfo{"a": {}, "b": {obsolete: true}}
	h.extra.Store(&limited)
	assertStale(version)
	if readMonitor(t, h, "log", nil)["version"] != journalVersion {
		t.Fatal("ordinary journal version changed without a write")
	}
	current := readMonitor(t, h, "stats", q)
	if current["saved"] != 29 || readMonitor(t, h, "log", q)["count"] != 29 {
		t.Fatal("revoked DVC or obsolete channel still included")
	}
	if err := h.write(sampleCall("a", "denied", time.Now(), nil)); err != nil {
		t.Fatal(err)
	}
	assertStale(current["version"].(string))
}

func TestDailyReportUTCAndCoverage(t *testing.T) {
	h := testHistory(t, map[string]channelInfo{"a": {}})
	today := time.Now().UTC().Truncate(24 * time.Hour)
	yesterday := today.Add(-24 * time.Hour)
	if _, err := h.db.Exec("UPDATE daily_meta SET since=?", yesterday.UnixNano()); err != nil {
		t.Fatal(err)
	}
	if err := h.write(append(sampleCall("a", "denied", today.Add(-time.Nanosecond), nil), sampleCall("a", "active", today, nil)...)); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"daily": {"1"}, "from": {yesterday.Format(time.RFC3339)}, "to": {today.Format(time.RFC3339)}}
	s := readMonitor(t, h, "stats", q)
	if s["totals"].(totals).Denied != 1 || s["saved"] != 1 || s["partial"] != false || s["incomplete_day"] != false {
		t.Fatal(s)
	}
	raw, _ := json.Marshal(s["totals"])
	if !strings.Contains(string(raw), `"Average":null,"Rate":null`) {
		t.Fatal(string(raw))
	}
	q.Set("from", today.Format(time.RFC3339))
	q.Del("to")
	s = readMonitor(t, h, "stats", q)
	if s["incomplete_day"] != true || s["saved"] != 1 || s["totals"].(totals).Active != 1 || s["to"] != today.Add(24*time.Hour) {
		t.Fatal(s)
	}
	for _, bad := range []string{"invalid", today.Add(time.Nanosecond).Format(time.RFC3339Nano), "2026-01-01T00:00:00+03:00", "2300-01-01T00:00:00Z"} {
		q.Set("from", bad)
		if _, status := h.read(t.Context(), "/ui/stats", q); status != 400 {
			t.Fatal(bad, status)
		}
	}
	q.Set("from", yesterday.Add(-24*time.Hour).Format(time.RFC3339))
	if v := readMonitor(t, h, "stats", q); v["reason"] != "before_collection" || v["partial"] != true {
		t.Fatal(v)
	}
	if _, err := h.db.Exec("UPDATE daily_meta SET reason='interrupted', gap=?", today.UnixNano()); err != nil {
		t.Fatal(err)
	}
	if v := readMonitor(t, h, "stats", q); v["reason"] != "interrupted" || v["partial"] != true {
		t.Fatal(v)
	}
	h.markGap()
	if v := readMonitor(t, h, "stats", q); v["reason"] != "history_gap" || v["gap"] == nil {
		t.Fatal(v)
	}
	// An empty allowlist must not mean every channel.
	empty := map[string]channelInfo{}
	h.extra.Store(&empty)
	if v := readMonitor(t, h, "stats", q); v["totals"].(totals).Count != 0 || v["saved"] != 0 || v["reason"] != "history_gap" {
		t.Fatal(v)
	}
}

func TestDailyReportEmptyAfterGap(t *testing.T) {
	h := testHistory(t, map[string]channelInfo{"a": {}})
	now := time.Now().UTC()
	q := url.Values{"daily": {"1"}, "tool": {"absent"}, "from": {now.Truncate(24 * time.Hour).Add(-24 * time.Hour).Format(time.RFC3339)}}
	// The most recent specific reason must survive an empty result, even
	// if coverage also starts later and there is an older writer gap.
	h.gap.Store(now.Add(-time.Second).UnixNano())
	for _, code := range []string{"late_unmatched", "late_expired", "late_ambiguous", "daily_age", "daily_limit", "late_limit"} {
		if _, err := h.db.Exec("UPDATE daily_meta SET gap=?, reason=?", now.UnixNano(), code); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"stats", "log"} {
			r := readMonitor(t, h, path, q)
			if r["saved"] != 0 || r["partial"] != true || r["reason"] != code || r["gap"] != now {
				t.Fatal(code, path, r)
			}
			if path == "stats" && r["totals"].(totals) != (totals{}) || path == "log" && r["count"] != 0 {
				t.Fatal(code, path, r)
			}
		}
	}
}

// Measure the first journal page and daily report for 100,000 groups,
// 800,000 calls and 100,000 retained cards. Exclude setup from timings.
func BenchmarkDailyReport(b *testing.B) {
	scope := map[string]channelInfo{}
	for i := 0; i < 16; i++ {
		scope["ch"+strconv.Itoa(i)] = channelInfo{}
	}
	h := openHistory(filepath.Join(b.TempDir(), "calls.sqlite3"), scope, defaultLimits)
	b.Cleanup(h.close)
	if h.db == nil {
		b.Fatal("failed to open test history")
	}
	_, err := h.db.Exec(`WITH RECURSIVE seq(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM seq WHERE i<99999)
	INSERT INTO daily(day,channel,project,tool,mode,proxy,build,epf,outcome,n,measured,ms)
	SELECT ?-86400000000000*(i/320), 'ch'||(i%16), 'p'||(i%2), 'tool_'||((i/16)%20), 'file','0.2.0','26.D26.P06','26.D26.P06','success',8,7,700 FROM seq`, time.Now().UTC().Truncate(24*time.Hour).UnixNano())
	if err != nil {
		b.Fatal(err)
	}
	if _, err = h.db.Exec(`INSERT INTO calls(id,started,channel,project,tool,outcome,duration,record,daily_id)
		SELECT 'id'||id,day,channel,project,tool,outcome,100,'{}',id FROM daily`); err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name, channel string
		saved         int
	}{{"all", "", 100000}, {"channel", "ch1", 6250}} {
		q := url.Values{"daily": {"1"}, "channel": {tc.channel}}
		for _, path := range []string{"stats", "log"} {
			b.Run(tc.name+"/"+path, func(b *testing.B) {
				for b.Loop() {
					res, status := h.read(b.Context(), "/ui/"+path, q)
					if status != 200 || res["saved"] != tc.saved || path == "stats" && res["totals"].(totals).Count != 8*tc.saved {
						b.Fatalf("status=%d saved=%v totals=%v", status, res["saved"], res["totals"])
					}
				}
			})
		}
	}
}
