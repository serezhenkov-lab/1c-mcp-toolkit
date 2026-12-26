package main

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestDVCReadRetention(t *testing.T) {
	h := testDVCHub(t)
	j := h.j
	for i, kind := range []string{"unconfirmed", "private", "explicit", "returned"} {
		s, c := receiptSession(h, kind)
		c.internalRead = i != 2
		if why := s.reserve(c); why != "" {
			t.Fatal(why)
		}
		if c.internalRead {
			if len(privateReadKey(c.key)) <= 128 {
				t.Fatal("internal namespace overlaps client IDs")
			}
			v, err := j.snapshot(kind, c.key.Operation)
			if err != nil || v["request_id"] != nil {
				t.Fatal("leaked private key")
			}
		}
		if kind == "returned" && !s.route.protectRead(c) {
			t.Fatal("key promotion failed")
		}
		b, _ := json.Marshal(object{"id": c.key.Operation, "data": "ok", "success": true})
		if _, err := s.save(receiptMessage(c, b), b); err != nil {
			t.Fatal(err)
		}
		if kind != "unconfirmed" {
			if err := s.confirmReady(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, e := j.db.Exec("UPDATE operations SET expires=0"); e != nil {
		t.Fatal(e)
	}
	if _, e := j.db.Exec("CREATE TEMP TRIGGER sweep_fault BEFORE DELETE ON operations BEGIN SELECT RAISE(ABORT,'interrupted'); END"); e != nil {
		t.Fatal(e)
	}
	if _, e := j.sweep(); e == nil {
		t.Fatal("fault was ignored")
	}
	dispatchCount(t, j, "SELECT count(*) FROM dvc_delivery", 4)
	if _, e := j.db.Exec("DROP TRIGGER sweep_fault"); e != nil {
		t.Fatal(e)
	}
	if _, e := j.sweep(); e != nil {
		t.Fatal(e)
	}
	dispatchCount(t, j, "SELECT count(*) FROM dvc_delivery", 3)
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE channel='private'", 0)
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE channel IN ('explicit','returned') AND state='result_expired' AND internal_read=0", 2)
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE channel='unconfirmed' AND ack_pending=1 AND state='result_expired'", 1)
}

func TestDVCProtectReturnedReadAcrossRestart(t *testing.T) {
	cfg := defaultSettings()
	cfg.journal = filepath.Join(t.TempDir(), "operations.sqlite3")
	index, e := loadCatalog()
	if e != nil {
		t.Fatal(e)
	}
	open := func() *dvcHub {
		h, e := openDVC(cfg, &sync.Mutex{}, map[string]*lane{}, nil, index)
		if e != nil {
			t.Fatal(e)
		}
		return h
	}
	h := open()
	w := localDVC(t, h)
	m := testHello()
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[m.Channel]
	done := make(chan object, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { done <- r.invoke(ctx, "execute_query", object{"query": "SELECT 1"}) }()
	req := receiveDVC(t, w, dRequest)
	cancel()
	timeout := <-done
	key, _ := timeout["request_id"].(string)
	if !dvcUUID(key) || timeout["operation_id"] != req["operation_id"] {
		t.Fatal(timeout)
	}
	resultDVC(t, w, gen, req, "late")
	readyDVC(t, h, w, gen)
	stopped := dvcStopped(r)
	w.pipe.Close()
	<-stopped
	if _, e = h.j.db.Exec("UPDATE operations SET expires=0"); e != nil {
		t.Fatal(e)
	}
	if _, e = h.j.sweep(); e != nil {
		t.Fatal(e)
	}
	h.j.close()
	h = open()
	defer h.j.close()
	r = h.routes[m.Channel]
	for _, query := range []string{"SELECT 1", "SELECT 2"} {
		got := r.invoke(t.Context(), "execute_query", object{"query": query, "request_id": key})
		if query == "SELECT 1" && (got["operation_id"] != req["operation_id"] || got["status"] != "result_expired") || query == "SELECT 2" && got["error"] != "request_conflict" {
			t.Fatal(got)
		}
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE internal_read=0", 1)
}

func TestFullLegacyJournals(t *testing.T) {
	for _, protected := range []bool{false, true} {
		_, l, j := localFixture(t)
		h := testDVCHub(t)
		if protected {
			j = h.j
		}
		_, err := j.db.Exec(`WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<100000)
 INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,expires)
 SELECT n,'history',n,'fp','execute_query','result_expired',1,1,0 FROM seq`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = j.sweep(); err != nil {
			t.Fatal(err)
		}
		if err = j.refresh(); err != nil {
			t.Fatal(err)
		}
		if j.report()["reason"] != "key_limit" || j.report()["payload_bytes"] != int64(0) {
			t.Fatal(j.report())
		}
		t.Logf("DVC=%t key_limit keys=%d used=%d bytes", protected, j.report()["keys"], j.report()["used_bytes"])
		if v, e := j.snapshot("history", "1"); e != nil || v["status"] != "result_expired" {
			t.Fatal(v, e)
		}
		if protected {
			s, c := receiptSession(h, "second")
			if why := s.reserve(c); why != "key_limit" {
				t.Fatal(why)
			}
		} else if _, _, e := j.reserve(l, lookupArgs{RequestID: "other"}, "", nil); e == nil || e.(*quotaError).reason != "key_limit" {
			t.Fatal(e)
		}
		dispatchCount(t, j, "SELECT count(*) FROM operations", keyLimit)
	}
}

func TestDVCCompletionReserve(t *testing.T) {
	h := testDVCHub(t)
	j := h.j
	a, x := receiptSession(h, "a")
	b, y := receiptSession(h, "b")
	x.internalRead = true
	if why := b.reserve(y); why != "" {
		t.Fatal(why)
	}
	if _, e := j.db.Exec(`INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,expires,result_bytes,internal_read)
 VALUES('prior','a','not-public','fp','execute_query','succeeded',1,1,unixepoch()+10,?,1)`, readBytesPerChannel); e != nil {
		t.Fatal(e)
	}
	if why := a.reserve(x); why != "channel_read_limit" {
		t.Fatal(why)
	}
	if _, e := j.db.Exec("UPDATE operations SET internal_read=0,result_bytes=? WHERE id='prior'", payloadLimit-resultLimit); e != nil {
		t.Fatal(e)
	}
	if why := a.reserve(x); why != "completion_reserve" {
		t.Fatal(why)
	}
	if e := j.refresh(); e != nil || j.report()["reserved_bytes"] != int64(resultLimit) {
		t.Fatal(e, j.report())
	}
	body, _ := json.Marshal(boundaryBody(t, resultLimit, y.key.Operation))
	if _, e := b.save(receiptMessage(y, body), body); e != nil {
		t.Fatal(e)
	}
	if why := a.reserve(x); why != "payload_limit" {
		t.Fatal(why)
	}
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE channel='b' AND state='succeeded' AND reserve_bytes=0", 1)
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE channel='a'", 1)
}

func TestDVCShortReceipt(t *testing.T) {
	for _, tc := range []struct {
		open, dispatch bool
		state          string
		invalid        bool
	}{
		{true, true, "succeeded", false}, {true, true, "failed", false}, {true, true, "unknown", false}, {true, true, "rejected", false},
		{false, true, "succeeded", true}, {true, false, "succeeded", true}, {true, true, "invented", true}, {true, true, "extra", true}, {false, false, "", false},
	} {
		h := testDVCHub(t)
		s, c := receiptSession(h, "case")
		s.shortResult = tc.dispatch
		if why := s.reserve(c); why != "" {
			t.Fatal(why)
		}
		s.shortResult = tc.open
		v := object{"id": c.key.Operation, "success": false, "error": "message_too_large"}
		if tc.state != "" {
			v["execution_outcome"], v["result_available"] = tc.state, false
		}
		if tc.state == "rejected" {
			v["rejection_reason"] = "mode_deny"
		}
		if tc.state == "extra" {
			v["execution_outcome"] = "succeeded"
			v["data"] = "partial"
		}
		b, _ := json.Marshal(v)
		m := receiptMessage(c, b)
		out, e := s.save(m, b)
		if tc.invalid {
			if e == nil {
				t.Fatal("accepted unsupported receipt", tc)
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NULL", 1)
			continue
		}
		if e != nil {
			t.Fatal(e)
		}
		want := tc.state
		if want == "" {
			want = "unknown"
		}
		if out["success"] != false || out["execution_outcome"] != want {
			t.Fatal(tc, out)
		}
		if _, e = s.save(m, b); e != nil {
			t.Fatal("replay failed", e)
		}
		snap, e := h.j.snapshot("case", c.key.Operation)
		if e != nil || snap["status"] != want || snap["result_available"] != false || snap["result_unavailable_reason"] != "message_too_large" {
			t.Fatal(snap, e)
		}
		m.FP = strings.Repeat("b", 64)
		if _, e = s.save(m, b); e == nil {
			t.Fatal("ignored changed fingerprint")
		}
		m.Delivery = uuid.NewString()
		if _, e = s.save(m, b); e == nil {
			t.Fatal("ignored changed delivery")
		}
	}
}
