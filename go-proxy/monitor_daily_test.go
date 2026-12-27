package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func dailyStats(t *testing.T, h *callHistory) object {
	t.Helper()
	return readMonitor(t, h, "stats", url.Values{"daily": {"1"}})
}

func unresolvedCall(at time.Time, job string, ms *int64) []callEvent {
	c := sampleCall("a", "unknown", at, ms)
	c[1].Job = job
	c[1].Session = "session"
	return c
}

func TestDailyFourCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "calls.sqlite3")
	scope := map[string]channelInfo{"a": {Project: "p1"}}
	limits := defaultLimits
	limits.count = 1
	h := openHistory(path, scope, limits)
	mid := time.Now().UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
	a, b, c := int64(100), int64(300), int64(200)
	batch := []callEvent{inventoryEvent("a", mid.Add(-2*time.Hour), "file", "26.D26.P06", "execute_query")}
	batch = append(batch, sampleCall("a", "success", mid.Add(-time.Hour), &a)...)
	batch = append(batch, sampleCall("a", "success", mid.Add(-time.Nanosecond), &b)...)
	unknown := unresolvedCall(mid, "late", nil)
	batch = append(batch, unknown...)
	batch = append(batch, sampleCall("a", "error", mid.Add(time.Second), &c)...)
	h.flush(batch)
	first := dailyStats(t, h)
	if first["saved"] != 1 || first["totals"].(totals).Unknown != 1 || readMonitor(t, h, "log", nil)["count"] != 1 {
		t.Fatal(first)
	}
	h.close()
	h = openHistory(path, map[string]channelInfo{"a": {Project: "new"}}, limits)
	defer h.close()
	before := dailyStats(t, h)["version"].(string)
	late := callEvent{Channel: "a", Stage: "received", Job: "late", Session: "session", Receipt: "success", At: mid.Add(24 * time.Hour)}
	h.flush([]callEvent{late})
	if _, code := h.read(t.Context(), "/ui/log", url.Values{"daily": {"1"}, "version": {before}}); code != 409 {
		t.Fatal("stale version", code)
	}
	v := dailyStats(t, h)["version"]
	h.flush(append([]callEvent{late}, unknown...))
	result := dailyStats(t, h)
	totals4 := result["totals"].(totals)
	if totals4.Count != 4 || totals4.Success != 3 || totals4.Errors != 1 || totals4.Unknown != 0 || totals4.Measured != 3 || totals4.Milliseconds != 600 || result["saved"] != 1 || result["version"] != v {
		t.Fatal(result)
	}
	var m struct{ Rate, Average float64 }
	raw, _ := json.Marshal(totals4)
	if err := json.Unmarshal(raw, &m); err != nil || m.Rate != .25 || m.Average != 200 {
		t.Fatal(string(raw), err)
	}
	groups := result["groups"].(map[string]map[string]*totals)
	if len(groups["day"]) != 2 || groups["day"][mid.Format(time.DateOnly)].Count != 2 || groups["day"][mid.Format(time.DateOnly)].Success != 1 || groups["project"]["p1"].Count != 4 || groups["mode"]["file"].Count != 4 {
		t.Fatal(result)
	}
	if _, code := h.read(t.Context(), "/ui/call", url.Values{"id": {unknown[0].ID}}); code != 404 {
		t.Fatal("late receipt recreated a card")
	}
	t.Logf("4 calls / 1 retained: %s", raw)
}

func TestDailyRetentionAndBrowser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "calls.sqlite3")
	scope := map[string]channelInfo{"a": {Project: "p1", Connection: "file"}}
	limits := defaultLimits
	limits.count = 200
	h := openHistory(path, scope, limits)
	started := time.Now()
	stamp := started.UTC().Truncate(24 * time.Hour).Add(-time.Hour)
	ms := int64(100)
	h.flush([]callEvent{inventoryEvent("a", stamp, "file", "26.D26.P06", "execute_query")})
	for i := 0; i < 1000; i += 50 {
		var batch []callEvent
		for j := 0; j < 50; j++ {
			batch = append(batch, sampleCall("a", "success", stamp.Add(time.Millisecond*time.Duration(i+j)), &ms)...)
		}
		h.flush(batch)
	}
	elapsed := time.Since(started)
	if h.gapTime() != nil {
		t.Fatal("gap", h.gapTime())
	}
	h.close()
	h = openHistory(path, scope, limits)
	defer h.close()
	startRead := time.Now()
	result := dailyStats(t, h)
	elapsedRead := time.Since(startRead)
	if result["totals"].(totals).Success != 1000 || result["saved"] != 200 || readMonitor(t, h, "stats", nil)["totals"].(totals).Count != 200 || readMonitor(t, h, "log", url.Values{"daily": {"1"}})["count"] != 200 {
		t.Fatal(result)
	}
	var integrity string
	if err := h.db.QueryRow("PRAGMA quick_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatal(integrity, err)
	}
	size, _ := os.Stat(path)
	t.Logf("1000 calls, 200 retained; writer+prune %v, daily read %v, file %d bytes", elapsed, elapsedRead, size.Size())
	if os.Getenv("TOOLKIT_TEST_BROWSER") == "1" {
		m := &proxyMonitor{history: h, channels: scope}
		srv := httptest.NewUnstartedServer(m)
		m.host = srv.Listener.Addr().String()
		srv.Start()
		defer srv.Close()
		cmd := exec.CommandContext(t.Context(), "node", "verify_monitor_daily.cjs", srv.URL)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		} else {
			t.Log(string(out))
		}
	}
}

func TestDailyRecoveryAndMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "calls.sqlite3")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(historySchema); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Add(-time.Hour)
	if _, err = db.Exec(`INSERT INTO calls(id,channel,started,project,tool,outcome,record) VALUES('legacy','a',?,'p','execute_query','success','{}')`, at.UnixNano()); err != nil {
		t.Fatal(err)
	}
	db.Close()
	scope := map[string]channelInfo{"a": {Project: "p"}}
	h := openHistory(path, scope, defaultLimits)
	if result := dailyStats(t, h); result["totals"].(totals).Count != 0 || readMonitor(t, h, "log", nil)["count"] != 1 {
		t.Fatal("pre-migration reconstructed", result)
	}
	active := sampleCall("a", "active", at, nil)
	pending := unresolvedCall(at.Add(time.Minute), "waiting", nil)
	h.flush(append(active, pending...))
	// Close the writer connection without its normal dirty=0 shutdown.
	h.db.Close()
	h.close()
	for i := 0; i < 2; i++ {
		h = openHistory(path, scope, defaultLimits)
		result := dailyStats(t, h)
		if result["totals"].(totals).Unknown != 2 || result["saved"] != 2 || result["reason"] != "interrupted" || readMonitor(t, h, "log", nil)["count"] != 3 {
			t.Fatal(result)
		}
		h.close()
	}
}

func TestDailyLateBoundaries(t *testing.T) {
	for _, caseName := range []string{"ambiguous", "expired", "correct", "tracked", "nolink", "conflict"} {
		t.Run(caseName, func(t *testing.T) {
			h := testHistory(t, map[string]channelInfo{"a": {}})
			at := time.Now().UTC().Add(-time.Hour)
			duration := int64(0)
			c := unresolvedCall(at, "job", &duration)
			if caseName == "tracked" {
				c[1].Operation = "operation"
			}
			h.flush(c)
			if _, err := h.db.Exec("DELETE FROM calls"); err != nil {
				t.Fatal(err)
			}
			e := callEvent{Channel: "a", At: at.Add(time.Minute), Stage: "received", Job: "job", Session: "session", Receipt: "success"}
			switch caseName {
			case "ambiguous":
				h.flush(unresolvedCall(at.Add(time.Second), "job", nil))
			case "expired":
				e.At = at.Add(30 * 24 * time.Hour)
			case "nolink":
				e.Session = "other"
			}
			h.flush([]callEvent{e, e})
			if caseName == "conflict" {
				e.Stage, e.Receipt = "conflict", "unknown"
				h.flush([]callEvent{e, e})
			}
			r := dailyStats(t, h)
			sum := r["totals"].(totals)
			want := map[string]string{"ambiguous": "late_ambiguous", "expired": "late_expired", "nolink": "late_unmatched"}[caseName]
			if want != "" && r["reason"] != want {
				t.Fatal(caseName, r)
			}
			if caseName == "correct" {
				if sum.Count != 1 || sum.Success != 1 || sum.Measured != 1 || sum.Milliseconds != 0 {
					t.Fatal(r)
				}
			} else if sum.Unknown != sum.Count || sum.Count == 0 || sum.Measured != 0 {
				t.Fatal(r)
			}
		})
	}
}

func TestDailyLimitsAndFailedTransaction(t *testing.T) {
	limits := defaultLimits
	limits.daily.groups = 2
	limits.daily.links = 1
	limits.count = 1
	h := openHistory(filepath.Join(t.TempDir(), "calls.sqlite3"), map[string]channelInfo{"a": {}}, limits)
	defer h.close()
	at := time.Now().UTC().Truncate(24 * time.Hour).Add(-time.Hour)
	h.flush(append(unresolvedCall(at, "first", nil), unresolvedCall(at.Add(time.Second), "second", nil)...))
	h.flush(sampleCall("a", "success", at.Add(time.Minute), nil))
	if v := dailyStats(t, h); v["reason"] != "late_limit" || v["totals"].(totals).Count != 3 {
		t.Fatal(v)
	}
	h.flush(sampleCall("a", "error", at.Add(2*time.Minute), nil))
	if v := dailyStats(t, h); v["reason"] != "daily_limit" || !v["partial"].(bool) {
		t.Fatal(v)
	}
	if _, err := h.db.Exec("CREATE TRIGGER fail_card BEFORE INSERT ON calls BEGIN SELECT raise(ABORT,'test'); END"); err != nil {
		t.Fatal(err)
	}
	before := dailyStats(t, h)["totals"].(totals)
	h.flush(sampleCall("a", "error", at.Add(3*time.Minute), nil))
	if v := dailyStats(t, h); v["totals"].(totals) != before || v["reason"] != "history_gap" {
		t.Fatal("not atomic", v)
	}
	if _, err := h.db.Exec("DROP TRIGGER fail_card"); err != nil {
		t.Fatal(err)
	}
	h.limits.daily.days = 1
	h.flush(nil)
	if v := dailyStats(t, h); v["totals"].(totals).Count != 0 || v["reason"] != "daily_age" || v["saved"] != 0 {
		t.Fatal(v)
	}
	if readMonitor(t, h, "log", nil)["count"] != 1 {
		t.Fatal("daily eviction removed card")
	}
}

func TestDailyDowngrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "calls.sqlite3")
	scope := map[string]channelInfo{"a": {}}
	h := openHistory(path, scope, defaultLimits)
	h.flush(sampleCall("a", "success", time.Now().UTC().Add(-time.Minute), nil))
	h.close()
	// Previous writer changes the journal without daily accounting. Its
	// deletes must not install unbounded replay guards on the old version.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(historySchema); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = db.QueryRow("SELECT count(*) FROM calls WHERE outcome='success'").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err = db.Exec(`UPDATE coverage SET version='previous',dirty=0;
 DELETE FROM calls;
 INSERT INTO calls(id,channel,started,project,tool,outcome,record) VALUES('old','a',?,'','execute_query','success','{}')`, time.Now().UnixNano()); err != nil {
		t.Fatal(err)
	}
	db.Close()
	h = openHistory(path, scope, defaultLimits)
	defer h.close()
	if v := dailyStats(t, h); v["reason"] != "collection_paused" || v["totals"].(totals).Count != 1 || v["saved"] != 0 {
		t.Fatal(v)
	}
	if err = h.db.QueryRow("SELECT count(*) FROM daily_late").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if readMonitor(t, h, "log", nil)["count"] != 1 {
		t.Fatal("old journal inaccessible")
	}
}

func TestDailyStoragePressure(t *testing.T) {
	limits := defaultLimits
	limits.pages = 64
	h := openHistory(filepath.Join(t.TempDir(), "calls.sqlite3"), map[string]channelInfo{"a": {}}, limits)
	defer h.close()
	stamp := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 900; i += 4 {
		var b []callEvent
		for j := i; j < i+4; j++ {
			c := sampleCall("a", "success", stamp.Add(time.Duration(j)*time.Millisecond), nil)
			c[0].Tool = fmt.Sprintf("test_monitor_long_operation_name_for_retention_pressure_%03d", j)
			b = append(b, c...)
		}
		h.flush(b)
	}
	var pages int
	var reason, check string
	if err := h.db.QueryRow("SELECT page_count,reason FROM pragma_page_count,daily_meta").Scan(&pages, &reason); err != nil || pages > limits.pages || reason != "storage_pressure" {
		t.Fatal(pages, reason, err, h.gapTime(), dailyStats(t, h)["totals"])
	}
	if err := h.db.QueryRow("PRAGMA quick_check").Scan(&check); err != nil || check != "ok" {
		t.Fatal(err, check)
	}
	if v := dailyStats(t, h); !v["partial"].(bool) || v["totals"].(totals).Count >= 900 {
		t.Fatal(v)
	}
	if err := h.write(sampleCall("a", "error", stamp.Add(time.Minute), nil)); err != nil {
		t.Fatal(err)
	}
	if n := dailyStats(t, h)["totals"].(totals).Errors; n != 1 {
		t.Fatal("writer did not recover", n)
	}
}
