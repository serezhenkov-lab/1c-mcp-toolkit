package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestCleanupConfig(t *testing.T) {
	for _, s := range []string{`""`, `"0s"`, `"1s"`, `"-1h"`, `"24"`, `24`, `null`, `"bad"`} {
		var cfg settings
		if json.Unmarshal([]byte(`{"journal_cleanup_interval":`+s+"}"), &cfg) == nil {
			t.Fatal("accepted", s)
		}
	}
	var cfg settings
	if err := json.Unmarshal([]byte(`{"journal_cleanup_interval":"1h30m"}`), &cfg); err != nil || time.Duration(cfg.JournalCleanupInterval) != 90*time.Minute {
		t.Fatal(cfg, err)
	}
}

func TestRetentionBatch(t *testing.T) {
	_, _, j := localFixture(t)
	_, err := j.db.Exec(`WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<130)
 INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,expires,result,result_bytes,progress,progress_bytes)
 SELECT n,'alpha',n,'old','execute_code',CASE WHEN n=130 THEN 'running' WHEN n=129 THEN 'unknown' WHEN n=128 THEN 'awaiting_approval' WHEN n=127 THEN 'queued' WHEN n=126 THEN 'failed' WHEN n=125 THEN 'rejected' ELSE 'succeeded' END,
 1,1,0,'{}',2,'{}',2 FROM seq`)
	if err != nil {
		t.Fatal(err)
	}
	if more, err := j.sweep(); err != nil || !more {
		t.Fatal(more, err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE state='result_expired'", batchRows)
	if _, err = j.sweep(); err != nil {
		t.Fatal(err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE state='result_expired' AND result IS NULL AND progress IS NULL AND result_bytes=0 AND progress_bytes=0", 126)
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE result='{}' AND progress='{}' AND state IN ('unknown','running','queued','awaiting_approval')", 4)
	dispatchCount(t, j, "SELECT count(*) FROM operations", 130)
}

func TestRetentionLateReceipt(t *testing.T) {
	_, l, j := localFixture(t)
	args := lookupArgs{RequestID: "keep", Code: "original", ExecutionContext: "server"}
	id, _, err := j.reserve(l, args, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = j.abandon(id, "delivery_unknown"); err != nil {
		t.Fatal(err)
	}
	sid := filepath.Base(l.directory)
	if _, err = j.db.Exec(`INSERT INTO file_dispatch(channel,session,id,role,tool,risk,operation_id,fingerprint,expires_at,state,created,updated,reason)
 VALUES(?,?,?,'active','execute_code','code',?,'digest','0','unknown',0,0,'delivery_unknown')`, l.name, sid, id, id); err != nil {
		t.Fatal(err)
	}
	records, err := l.outstanding()
	if err != nil || len(records) != 1 {
		t.Fatal(records, err)
	}
	done := make(chan error, 1)
	go func() { _, e := j.sweep(); done <- e }()
	if err = l.receipt(records[0], object{"id": id, "success": true, "data": "late"}, "hash"); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	snap, err := j.snapshot(l.name, id)
	if err != nil || snap["status"] != "succeeded" || snap["result"].(object)["data"] != "late" {
		t.Fatal(snap, err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE receipt='hash' AND cleaned=0", 1)
}

func TestRetentionLimits(t *testing.T) {
	_, l, j := localFixture(t)
	a := lookupArgs{RequestID: "secret", Code: "old", ExecutionContext: "server"}
	id, _, err := j.reserve(l, a, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = j.abandon(id, "delivery_unknown"); err != nil {
		t.Fatal(err)
	}
	reject := func(reason string) {
		t.Helper()
		if err := j.refresh(); err != nil {
			t.Fatal(err)
		}
		if r := j.report(); r["state"] != "full" || r["reason"] != reason {
			t.Fatal(r)
		}
		for _, tc := range []struct{ key, code, field, want string }{
			{"new", "x", "reason", reason}, {"secret", "old", "operation_id", id}, {"secret", "other", "error", "request_conflict"},
		} {
			out, e := j.submit(context.Background(), l, lookupArgs{RequestID: tc.key, Code: tc.code, ExecutionContext: "server"})
			if e != nil || out[tc.field] != tc.want {
				t.Fatal(out, e)
			}
		}
		snap, e := j.snapshot(l.name, id)
		if e != nil || snap["status"] != "unknown" {
			t.Fatal(snap, e)
		}
		dispatchCount(t, j, "SELECT count(*) FROM operations WHERE request_key='new'", 0)
		dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)
	}
	if _, err = j.db.Exec("PRAGMA max_page_count=512"); err != nil {
		t.Fatal(err)
	}
	reject("page_reserve")
	if _, err = j.db.Exec(`PRAGMA max_page_count=32768;
 WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<10000)
 INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated)
 SELECT n,'alpha',n,'old','execute_code','queued',1,1 FROM seq`); err != nil {
		t.Fatal(err)
	}
	reject("active_limit")
	if _, err = j.db.Exec("UPDATE operations SET state='unknown' WHERE state='queued'; UPDATE operations SET result_bytes=67108864 WHERE id='1'"); err != nil {
		t.Fatal(err)
	}
	reject("payload_limit")
}

func TestRetentionWarning(t *testing.T) {
	_, l, j := localFixture(t)
	if _, _, err := j.reserve(l, lookupArgs{RequestID: "key"}, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := j.db.Exec("UPDATE operations SET result_bytes=55000000"); err != nil {
		t.Fatal(err)
	}
	if err := j.refresh(); err != nil || j.report()["state"] != "warning" {
		t.Fatal(j.report(), err)
	}
	// A stalled disk must not stall the diagnostic endpoint.
	tx, err := j.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	done := make(chan object, 1)
	go func() { done <- j.report() }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("health blocked")
	}
}

func TestCleanupWhileIdleAndPressure(t *testing.T) {
	_, l, j := localFixture(t)
	_, err := j.db.Exec(`INSERT INTO operation_maintenance VALUES(1,unixepoch());
 INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,expires,result,result_bytes)
 VALUES('id','alpha','key','old','execute_code','succeeded',1,1,0,'{}',2)`)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); j.maintain(ctx) }()
	defer func() { cancel(); <-done }()
	wait := func(state string) {
		t.Helper()
		until := time.Now().Add(3 * time.Second)
		for time.Now().Before(until) {
			if j.report()["state"] == state {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal(j.report())
	}
	wait("ok")
	snap, err := j.snapshot(l.name, "id")
	if err != nil || snap["status"] != "result_expired" || snap["result"] != nil {
		t.Fatal(snap, err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE result IS NOT NULL", 1)
	if _, err = j.db.Exec("PRAGMA max_page_count=512"); err != nil {
		t.Fatal(err)
	}
	if _, created, err := j.reserve(l, lookupArgs{RequestID: "pressure"}, "", nil); err == nil || created {
		t.Fatal("admitted despite reserve")
	}
	wait("full")
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE result IS NULL AND state='result_expired'", 1)
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)
}

func TestRetentionPreservesEvidence(t *testing.T) {
	_, _, j := localFixture(t)
	if _, err := j.db.Exec(`INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated)
 VALUES('op','alpha','key','digest','execute_code','unknown',1,1);
 INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,expires,result,result_bytes)
 VALUES('dirty','alpha','dirty','digest','execute_code','succeeded',1,1,0,'{}',2);
 INSERT INTO file_dispatch(channel,session,id,role,tool,risk,operation_id,fingerprint,expires_at,state,created,updated,cleaned,receipt,ack_reaped)
 VALUES
 ('alpha','s','dirty','active','execute_code','code','dirty','digest','0','finished',1,0,0,'hash',0),
 ('alpha','s','op','active','execute_code','code','op','digest','0','finished',1,0,1,'hash',0),
 ('alpha','s','lost','active','execute_query','query',NULL,'digest','0','unknown',1,0,0,'',0),
 ('alpha','s','live','active','execute_query','query',NULL,'digest','0','published',1,0,0,'',0),
 ('alpha','s','pending','active','execute_query','query',NULL,'digest','0','finished',1,0,1,'v1:hash',0),
 ('alpha','s','received','active','execute_query','query',NULL,'digest','0','finished',1,0,1,'v1:hash',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := j.sweep(); err != nil {
		t.Fatal(err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 5)
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE id='dirty' AND result='{}'", 1)
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE id='received'", 0)
}
