package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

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
	if e != nil || snap["result"].(object)["data"] != data {
		t.Fatal("XML lost", e)
	}
	if _, e = s.save(m, b); e != nil {
		t.Fatal(e)
	}
	after, _ := h.j.snapshot("test", m.Operation)
	if snap["result_expires_at"] != after["result_expires_at"] {
		t.Fatal("TTL extended")
	}
	changed, _ := json.Marshal(object{"id": m.Operation, "success": false})
	if _, e = s.save(receiptMessage(c, changed), changed); e == nil {
		t.Fatal("conflict accepted")
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NULL", 0)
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
