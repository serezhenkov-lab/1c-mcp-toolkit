package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func dvcStopped(r *dvcRoute) <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active.stopped
}

func TestDVCReadyCannotClearAnotherUnknown(t *testing.T) {
	h := testDVCHub(t)
	s, a := receiptSession(h, "restore")
	if why := s.reserve(a); why != "" {
		t.Fatal(why)
	}
	raw, _ := json.Marshal(object{"id": a.key.Operation, "success": true})
	if _, err := s.save(receiptMessage(a, raw), raw); err != nil {
		t.Fatal(err)
	}
	_, err := h.j.db.Exec(`INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,error_code,ack_pending)
 VALUES('b','restore','b','fp','execute_code','unknown',2,2,'message_too_large',1);
 INSERT INTO dvc_delivery(operation,binding,delivery,origin,digest) VALUES('b',?,'db','origin',printf('%064d',1))`, s.route.binding)
	if err != nil {
		t.Fatal(err)
	}
	s.ackID = a.key.Operation
	if err = s.confirmReady(); !errors.Is(err, errDVCUnresolved) {
		t.Fatalf("allowed stale ready: %v", err)
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE ack_pending=1 AND id='b'", 1)
	dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE ack_pending=0", 1)
}

func TestDVCReviewedLegacyErrorKeepsDigestOnly(t *testing.T) {
	h := testDVCHub(t)
	s, c := receiptSession(h, "legacy")
	if why := s.reserve(c); why != "" {
		t.Fatal(why)
	}
	raw, _ := json.Marshal(object{"id": c.key.Operation, "success": false, "error": "message_too_large"})
	if _, e := s.save(receiptMessage(c, raw), raw); e != nil {
		t.Fatal(e)
	}
	k := c.key
	_, e := h.j.db.Exec("INSERT INTO dvc_review(operation,binding,delivery,origin,fingerprint,reviewed_at) VALUES(?,?,?,?,?,1)", k.Operation, s.route.binding, k.Delivery, k.Origin, k.FP)
	if e != nil {
		t.Fatal(e)
	}
	s.reviewedKey = &k
	if e = s.confirmReady(); e != nil {
		t.Fatal(e)
	}
	got, e := h.j.snapshot("legacy", k.Operation)
	if e != nil || got["status"] != "unknown" || got["result"] != nil || got["delivery_status"] != "reconciled" || got["result_available"] != false {
		t.Fatal(got, e)
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE length(digest)=64", 1)
}

func TestDVCRecoverSameChannel(t *testing.T) {
	for _, mode := range []string{"missing", "no_pending", "body", "lost_review_response", "lost_ready", "restart"} {
		t.Run(mode, func(t *testing.T) {
			cfg := defaultSettings()
			cfg.journal = filepath.Join(t.TempDir(), "operations.sqlite3")
			open := func() *dvcHub {
				idx, err := loadCatalog()
				if err != nil {
					t.Fatal(err)
				}
				h, err := openDVC(cfg, &sync.Mutex{}, map[string]*lane{}, nil, idx)
				if err != nil {
					t.Fatal(err)
				}
				return h
			}
			h := open()
			t.Cleanup(func() { h.j.close() })
			m := testHello()
			m.Tools = append(m.Tools, "execute_code")
			w := localDVC(t, h)
			gen := boundDVC(t, h, w, m, nil)
			readyDVC(t, h, w, gen)
			r := h.routes[m.Channel]
			original := r.token
			args := func(code string) object {
				return object{"code": code, "request_id": "same-key", "wait_timeout_ms": json.Number("0")}
			}
			submit := func(code string) object { return r.invoke(t.Context(), "execute_code_operation", args(code)) }
			issued := submit("test")
			req := receiveDVC(t, w, dRequest)
			id := req["operation_id"].(string)
			if issued["operation_id"] != id {
				t.Fatal("wrong operation")
			}
			running := keyDVC(req)
			running["generation"], running["state"] = gen, "running"
			sendDVC(t, w, dState, running)
			sendDVC(t, w, dPing, object{"generation": gen, "nonce": uuid.NewString()})
			receiveDVC(t, w, dPong)
			review := func(op string) bool { r.mu.Lock(); defer r.mu.Unlock(); return r.reviewLocked(op) }
			if review(id) {
				t.Fatal("review accepted on live session")
			}
			stopped := dvcStopped(r)
			if mode == "lost_ready" {
				r.mu.Lock()
				ok := resetAction().dvcResetLocked(r)
				r.mu.Unlock()
				if !ok {
					t.Fatal("reset not started")
				}
			} else {
				w.pipe.Close()
			}
			<-stopped
			if mode == "restart" {
				h.j.close()
				h = open()
				r = h.routes[m.Channel]
			}
			if v := r.status(); v["reconciliation_operation_id"] != id || v["can_dispatch"] != false {
				t.Fatal(v)
			}
			if got := submit("test"); got["status"] != "unknown" || got["operation_id"] != id {
				t.Fatal(got)
			}
			*m.Resume = true
			m.Caps = append(m.Caps, "recovery_v1")
			connect := func(pending object) {
				m.Attempt = uuid.NewString()
				w = localDVC(t, h)
				gen = boundDVC(t, h, w, m, pending)
			}
			missing := func() {
				msg := receiveDVC(t, w, dResume)
				if msg["operation_id"] != id {
					t.Fatal(msg)
				}
				msg["state"] = "result_missing"
				sendDVC(t, w, dState, msg)
			}
			connect(keyDVC(req))
			stopped = dvcStopped(r)
			missing()
			if receiveDVC(t, w, dError)["code"] != "reconciliation_required" {
				t.Fatal("unreviewed loss accepted")
			}
			<-stopped
			if review(uuid.NewString()) {
				t.Fatal("wrong operation reviewed")
			}
			if _, e := h.j.db.Exec("CREATE TEMP TRIGGER offline BEFORE INSERT ON dvc_review BEGIN SELECT RAISE(ABORT,'fail'); END"); e != nil {
				t.Fatal(e)
			}
			if review(id) {
				t.Fatal("write failure ignored")
			}
			if _, e := h.j.db.Exec("DROP TRIGGER offline"); e != nil {
				t.Fatal(e)
			}
			if !review(id) || review(id) {
				t.Fatal("approval not single-use")
			}
			if mode == "restart" {
				h.j.close()
				h = open()
				r = h.routes[m.Channel]
			}
			if r.token != original || len(h.routes) != 1 {
				t.Fatal("binding or credential changed")
			}
			if mode == "no_pending" {
				connect(nil)
			} else {
				connect(keyDVC(req))
				if mode == "body" {
					receiveDVC(t, w, dResume)
					resultDVC(t, w, gen, req, "late")
				} else {
					missing()
					if mode == "lost_review_response" {
						stopped = dvcStopped(r)
						w.pipe.Close()
						<-stopped
						dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NULL", 1)
						connect(keyDVC(req))
						missing()
					}
					reply := receiveDVC(t, w, dReconciled)
					if reply["generation"] != gen || reply["operation_id"] != id || reply["delivery_id"] != req["delivery_id"] || reply["origin"] != req["origin"] || reply["fp"] != req["fp"] {
						t.Fatal("wrong delivery")
					}
					if mode == "lost_ready" {
						receiveDVC(t, w, dSynced)
						stopped = dvcStopped(r)
						w.pipe.Close()
						<-stopped
						dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NULL", 1)
						connect(nil)
					}
				}
			}
			readyDVC(t, h, w, gen)
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_review WHERE closed_at IS NULL", 0)
			if got := submit("test"); got["operation_id"] != id || mode != "body" && (got["status"] != "unknown" || got["reconciled"] != true) || mode == "body" && got["status"] != "succeeded" {
				t.Fatal(got)
			}
			if submit("changed")["error"] != "request_conflict" {
				t.Fatal("reused original key")
			}
			done := make(chan object, 1)
			go func(ctx context.Context) { done <- r.invoke(ctx, "execute_query", object{"query": "SELECT 1"}) }(t.Context())
			query := receiveDVC(t, w, dRequest)
			if query["operation_id"] == id || query["job"].(object)["tool"] != "execute_query" {
				t.Fatal("reissued code")
			}
			resultDVC(t, w, gen, query, "1")
			readyDVC(t, h, w, gen)
			if (<-done)["success"] != true {
				t.Fatal("read unavailable after recovery")
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE tool='execute_code'", 1)
		})
	}
}
