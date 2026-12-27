package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestOperationStoreUnavailable(t *testing.T) {
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	l := newLane("offline")
	l.legacy()
	for _, mode := range []string{"absent", "closed", "read-only"} {
		t.Run(mode, func(t *testing.T) {
			var j *journal
			if mode != "absent" {
				j = admissionJournal(t)
			}
			if mode == "closed" {
				if err := j.db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "read-only" {
				if _, err := j.db.Exec("PRAGMA query_only=ON"); err != nil {
					t.Fatal(err)
				}
			}
			client := catalogClient(t, toolServer(l, j, defs, nil))
			reply := catalogCall(t, client, "execute_code_operation", object{"request_id": "new", "code": "test"})
			if reply["success"] != false || reply["error"] != "operation_store_unavailable" || reply["operation_id"] != nil {
				t.Fatal(reply)
			}
			want := "operation_store_unavailable"
			if mode == "read-only" {
				want = "operation_not_found"
				dispatchCount(t, j, "SELECT count(*) FROM operations", 0)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if _, err := j.snapshotContext(ctx, l.name, "test"); !errors.Is(err, context.Canceled) {
					t.Fatal("caller cancellation lost", err)
				}
			}
			reply = catalogCall(t, client, "get_operation", object{"operation_id": uuid.NewString()})
			if reply["success"] != false || reply["error"] != want || len(l.slot) != 0 || l.status()["queued_count"] != 0 {
				t.Fatal("unexpected dispatch or status", reply)
			}
		})
	}
}

func TestLegacyOperationReceipts(t *testing.T) {
	j := admissionJournal(t)
	for _, item := range []struct{ state, reason, delivery, expected string }{
		{"result_expired", "", "expired", "unknown"},
		{"failed", "message_too_large", "summary_only", "unknown"},
		{"failed", "result_storage_quota", "summary_only", "unknown"},
		{"failed", "result_serialization_failed", "summary_only", "unknown"},
		{"failed", startExpired, "not_dispatched", "not_dispatched"},
		{"failed", "not_dispatched", "not_dispatched", "not_dispatched"},
		{"unknown", "executor_restarted", "pending", "unknown"},
	} {
		id := uuid.NewString()
		_, err := j.db.Exec(`INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,error_code)
 VALUES(?,'legacy',?,'fp','execute_code',?,1,1,nullif(?,''))`, id, id, item.state, item.reason)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := j.snapshot("legacy", id)
		reason := item.reason
		if reason == "" {
			reason = "result_expired"
		}
		if err != nil || snap["success"] != true || snap["status"] != item.state || snap["result_available"] != false ||
			snap["execution_outcome"] != item.expected || snap["delivery_status"] != item.delivery || snap["result_unavailable_reason"] != reason {
			t.Fatal(snap, err)
		}
		if item.delivery == "summary_only" {
			if snap["result"].(object)["lifecycle_outcome"] != "unknown" {
				t.Fatal("old summary inferred execution", snap)
			}
			if _, err := j.db.Exec("UPDATE operations SET expires=0 WHERE id=?", id); err != nil {
				t.Fatal(err)
			}
			for _, sweep := range []bool{false, true} {
				if sweep {
					if _, err := j.sweep(); err != nil {
						t.Fatal(err)
					}
				}
				got, err := j.snapshot("legacy", id)
				if err != nil || got["delivery_status"] != "expired" || got["execution_outcome"] != "unknown" || got["result"] != nil {
					t.Fatal("expiry inferred execution", got, err)
				}
			}
		}
	}
}

func boundaryBody(t *testing.T, size int, id string) object {
	t.Helper()
	body := object{"success": true, "data": ""}
	if id != "" {
		body["id"] = id
	}
	head, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	body["data"] = strings.Repeat("a", size-len(head))
	return body
}

func TestReceiptBoundaries(t *testing.T) {
	for _, adapter := range []string{"http", "file", "dvc"} {
		for _, delta := range []int{-1, 0, 1} {
			t.Run(fmt.Sprintf("%s/%+d", adapter, delta), func(t *testing.T) {
				size := (4 << 20) + delta
				_, l, j := localFixture(t)
				args := lookupArgs{RequestID: "repeat", Code: "test"}
				var id string
				var err error
				if adapter == "dvc" {
					s, c := receiptSession(testDVCHub(t), l.name)
					j = s.route.h.j
					id = c.key.Operation
					if why := s.reserve(c); why != "" {
						t.Fatal(why)
					}
					body, _ := json.Marshal(boundaryBody(t, size, id))
					_, err = s.save(receiptMessage(c, body), body)
					if delta > 0 {
						if err == nil {
							t.Fatal("accepted oversized wire body")
						}
						dispatchCount(t, j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NULL", 1)
						return
					}
				} else {
					id, _, err = j.reserve(l, args, "", nil)
					if err != nil {
						t.Fatal(err)
					}
					out := boundaryBody(t, size, "")
					if adapter == "http" {
						if err = j.dispatchHTTP(l.name, id, "token"); err != nil {
							t.Fatal(err)
						}
						err = j.finishHTTP(l.name, id, "token", out, false)
						dispatchCount(t, j, "SELECT count(*) FROM http_delivery", 0)
					} else {
						if err = j.running(id); err != nil {
							t.Fatal(err)
						}
						sid := filepath.Base(l.directory)
						if _, err = j.db.Exec(`INSERT INTO file_dispatch(channel,session,id,role,tool,risk,operation_id,fingerprint,expires_at,state,created,updated,reason)
 VALUES(?,?,?,'active','execute_code','code',?,'digest','0','unknown',0,0,'delivery_unknown')`, l.name, sid, id, id); err != nil {
							t.Fatal(err)
						}
						records, e := l.outstanding()
						if e != nil || len(records) != 1 {
							t.Fatal(e)
						}
						out["id"] = id
						err = l.receipt(records[0], out, "hash")
						dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='finished' AND receipt='hash'", 1)
					}
					if prev, fresh, e := j.reserve(l, args, "", nil); e != nil || fresh || prev != id {
						t.Fatal("key forgotten", e)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				v, e := j.snapshot(l.name, id)
				if e != nil || v["success"] != true || v["execution_outcome"] != "succeeded" || v["result_available"] != (delta <= 0) {
					t.Fatal(v["status"], v["execution_outcome"], v["result_available"], e)
				}
				res, _ := v["result"].(object)
				if delta > 0 {
					if v["error"] != "result_storage_quota" || v["delivery_status"] != "summary_only" || res["success"] != false || res["data"] != nil {
						t.Fatal("missing explicit summary")
					}
				} else if v["delivery_status"] != "stored" || res["success"] != true || res["id"] != nil || res["data"] == nil {
					t.Fatal("body missing")
				}
			})
		}
	}
}

func receiptSession(h *dvcHub, name string) (*dvcSession, *dvcCall) {
	r := &dvcRoute{h: h, name: name, binding: uuid.NewString(), ready: true}
	s := &dvcSession{route: r, gen: uuid.NewString(), w: &dvcWire{lim: dvcMax}}
	r.active = s
	return s, &dvcCall{key: dvcKey{uuid.NewString(), uuid.NewString(), s.gen, strings.Repeat("a", 64)}, request: uuid.NewString(), tool: "execute_query"}
}

func receiptMessage(c *dvcCall, b []byte) dvcMessage {
	return dvcMessage{dvcKey: c.key, Body: b, Digest: digest(b), Generation: c.key.Origin}
}

func TestReceiptXMLAndReplay(t *testing.T) {
	h := testDVCHub(t)
	s, c := receiptSession(h, "test")
	if why := s.reserve(c); why != "" {
		t.Fatal(why)
	}
	data := strings.Repeat("<a/>", 320000)
	b := []byte(fmt.Sprintf(`{"success":true,"id":"%s","data":"%s"}`, c.key.Operation, data))
	m := receiptMessage(c, b)
	if _, e := s.save(m, b); e != nil {
		t.Fatal(e)
	}
	snap, e := h.j.snapshot("test", m.Operation)
	if e != nil || snap["result"].(object)["data"] != data || snap["ack_pending"] != true {
		t.Fatal("XML lost", e)
	}
	if _, e = s.save(m, b); e != nil {
		t.Fatal(e)
	}
	after, _ := h.j.snapshot("test", m.Operation)
	if snap["result_expires_at"] != after["result_expires_at"] || after["ack_pending"] != true {
		t.Fatal("replay changed TTL or acknowledged the result")
	}
	// A different binding with the same channel name cannot read a prior
	// operation by ID or recover its result by request key.
	other := &dvcRoute{h: h, name: s.route.name, binding: uuid.NewString()}
	for _, v := range []object{
		other.invoke(t.Context(), "get_operation", object{"operation_id": m.Operation}),
		other.invoke(t.Context(), "get_operation_by_request_id", object{"request_id": c.request}),
	} {
		if v["error"] != "operation_not_found" || v["operation_id"] != nil || v["result"] != nil {
			t.Fatal("DVC binding leaked a receipt")
		}
	}
	s.ackID = m.Operation
	if err := s.confirmReady(); err != nil {
		t.Fatal(err)
	}
	confirmed := s.route.snapshot(m.Operation)
	if confirmed["ack_pending"] == true || confirmed["result_available"] != true || confirmed["result_expires_at"] != snap["result_expires_at"] {
		t.Fatal("confirmation changed receipt availability or TTL")
	}
	changed, _ := json.Marshal(object{"id": m.Operation, "success": false})
	if _, e = s.save(receiptMessage(c, changed), changed); e == nil {
		t.Fatal("conflict accepted")
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NULL", 0)
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 1)
}

func TestReceiptStorageFailureAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operations.sqlite3")
	j, e := openJournal(path)
	if e != nil {
		t.Fatal(e)
	}
	l := newLane("test")
	l.available.Store(true)
	a := lookupArgs{RequestID: "key", Code: "dummy"}
	id, _, e := j.reserve(l, a, "", nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = j.dispatchHTTP(l.name, id, "token"); e != nil {
		t.Fatal(e)
	}
	if _, e = j.db.Exec("CREATE TEMP TRIGGER disk_failure BEFORE UPDATE OF result ON operations BEGIN SELECT RAISE(ABORT,'offline'); END"); e != nil {
		t.Fatal(e)
	}
	out := boundaryBody(t, (4<<20)+1, "")
	if j.finishHTTP(l.name, id, "token", out, false) == nil {
		t.Fatal("acknowledged uncommitted outcome")
	}
	dispatchCount(t, j, "SELECT count(*) FROM http_delivery", 1)
	j.close()
	j, e = openJournal(path)
	if e != nil {
		t.Fatal(e)
	}
	if j.finishHTTP(l.name, id, "wrong", out, true) == nil {
		t.Fatal("accepted wrong receipt")
	}
	if e = j.finishHTTP(l.name, id, "token", out, true); e != nil {
		t.Fatal(e)
	}
	j.close()
	j, e = openJournal(path)
	if e != nil {
		t.Fatal(e)
	}
	defer j.close()
	v, e := j.snapshot(l.name, id)
	if e != nil || v["execution_outcome"] != "succeeded" || v["result_available"] != false {
		t.Fatal(v["status"], e)
	}
	if prior, fresh, e := j.reserve(l, a, "", nil); fresh || prior != id || e != nil {
		t.Fatal(prior, fresh, e)
	}
	a.Code = "changed"
	if _, _, e := j.reserve(l, a, "", nil); e == nil || e.Error() != "request_conflict" {
		t.Fatal(e)
	}
}
