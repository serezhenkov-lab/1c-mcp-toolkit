package main

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestReceiptInterruptedMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operations.sqlite3")
	old, e := sql.Open("sqlite", path)
	if e != nil {
		t.Fatal(e)
	}
	// The previous reader stopped between independent ALTERs. No reliable
	// provenance can be inferred for a UUID, even when its result expired.
	_, e = old.Exec(`CREATE TABLE operations(id TEXT PRIMARY KEY,channel TEXT NOT NULL, request_key TEXT NOT NULL, fingerprint TEXT NOT NULL,
 tool TEXT NOT NULL,state TEXT NOT NULL,created REAL NOT NULL,updated REAL NOT NULL,expires REAL,result TEXT,result_bytes INTEGER NOT NULL DEFAULT 0,
 error_code TEXT,event_seq INTEGER NOT NULL DEFAULT 0,context TEXT,progress TEXT,progress_bytes INTEGER NOT NULL DEFAULT 0,
 execution_outcome TEXT,UNIQUE(channel,request_key));
 INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,result,result_bytes)
 VALUES ('a','x','a','fp','execute_code','succeeded',1,1,'{"success":true}',16),
 ('b','x','12345678-1234-4123-8123-123456789012','fp','execute_query','result_expired',1,1,NULL,0),
 ('c','x','c','fp','execute_code','running',1,1,NULL,0)`)
	old.Close()
	if e != nil {
		t.Fatal(e)
	}
	for range 2 {
		j, e := openJournal(path)
		if e != nil {
			t.Fatal(e)
		}
		for id, want := range map[string]string{"a": "succeeded", "b": "result_expired", "c": "unknown"} {
			got, err := j.snapshot("x", id)
			if err != nil || got["status"] != want || got["request_id"] == nil {
				j.close()
				t.Fatal(got, err)
			}
		}
		dispatchCount(t, j, "SELECT count(*) FROM operations WHERE internal_read=0", 3)
		j.close()
	}
}

func TestReceiptReservationSurvivesProgressAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operations.sqlite3")
	j, e := openJournal(path)
	if e != nil {
		t.Fatal(e)
	}
	_, e = j.db.Exec(`INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,reserve_bytes)
 VALUES('a','a','a','f','execute_code','queued',1,1,4194304),('b','b','b','f','execute_code','queued',1,1,4194304)`)
	if e != nil {
		t.Fatal(e)
	}
	if err := j.dispatchHTTP("a", "a", "protected"); err != nil {
		t.Fatal(err)
	}
	if err := j.running("b"); err != nil {
		t.Fatal(err)
	}
	if !j.observe("a", object{"lifecycle_event": "progress", "lifecycle_seq": json.Number("3"), "progress": object{
		"phase": "executing", "completed_count": json.Number("0"), "elapsed_ms": json.Number("1"), "last_confirmed_step": nil}}) {
		t.Fatal("progress failed")
	}
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE reserve_bytes+progress_bytes=4194304", 2)
	j.close()
	j, e = openJournal(path)
	if e != nil {
		t.Fatal(e)
	}
	defer j.close()
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE state='unknown' AND reserve_bytes>0 AND id='a'", 1)
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE state='unknown' AND reserve_bytes=0 AND id='b'", 1)
	if err := j.finishHTTP("a", "a", "protected", object{"success": true}, true); err != nil {
		t.Fatal(err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE reserve_bytes=0 AND progress_bytes=0", 2)
}

func TestReceiptShortInspectorLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operations.sqlite3")
	j, e := openJournal(path)
	if e != nil {
		t.Fatal(e)
	}
	defer j.close()
	_, e = j.db.Exec("INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated) VALUES('a','a','a','f','execute_code','queued',1,1)")
	if e != nil {
		t.Fatal(e)
	}
	observer, e := sql.Open("sqlite", path)
	if e != nil {
		t.Fatal(e)
	}
	defer observer.Close()
	tx, e := observer.Begin()
	if e != nil {
		t.Fatal(e)
	}
	var n int
	if e = tx.QueryRow("SELECT count(*) FROM operations").Scan(&n); e != nil || n != 1 {
		t.Fatal(e)
	}
	released := make(chan error, 1)
	time.AfterFunc(50*time.Millisecond, func() { released <- tx.Rollback() })
	if e = j.running("a"); e != nil {
		t.Fatal(e)
	}
	if e = <-released; e != nil {
		t.Fatal(e)
	}
}

func TestUnsentInternalReadExpires(t *testing.T) {
	h := testDVCHub(t)
	s, c := receiptSession(h, "noissue")
	c.internalRead = true
	if why := s.reserve(c); why != "" {
		t.Fatal(why)
	}
	if e := s.cancelUnsent(c, startExpired); e != nil {
		t.Fatal(e)
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE internal_read=1 AND expires>unixepoch() AND reserve_bytes=0", 1)
	if _, e := h.j.db.Exec("UPDATE operations SET expires=0"); e != nil {
		t.Fatal(e)
	}
	if _, e := h.j.sweep(); e != nil {
		t.Fatal(e)
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM operations", 0)
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
}
