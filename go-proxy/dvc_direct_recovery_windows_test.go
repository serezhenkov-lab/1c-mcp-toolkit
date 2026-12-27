package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A lost synchronous response must leave the same public operation that
// execute_code_operation would have created. Only the receipt is replayed.
func TestDVCDirectCodeRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, stage, final string
	}{
		{"lost_before_approval", "awaiting_approval", "rejected"},
		{"lost_after_start", "running", "succeeded"},
		{"caller_stopped_waiting", "running", "succeeded"},
		{"short_receipt", "running", "succeeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := testDVCHub(t)
			m := directCodeHello()
			m.Caps = append(m.Caps, "short_result_v1", "recovery_v1")
			w := localDVC(t, h)
			gen := boundDVC(t, h, w, m, nil)
			readyDVC(t, h, w, gen)
			r := h.routes[m.Channel]
			r.mu.Lock()
			available := r.publication.contains("execute_code")
			r.mu.Unlock()
			if !available {
				t.Fatal("direct_code_v1 was not negotiated")
			}
			const code = "Результат = Вычислить(\"40 + 2\");"
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan object, 1)
			go func() {
				done <- r.invoke(ctx, "execute_code", object{"code": code})
			}()
			req := receiveDVC(t, w, dRequest)
			id := req["operation_id"].(string)
			job := req["job"].(object)
			if job["tool"] != "execute_code" || job["id"] != id || !reflect.DeepEqual(job["params"], object{"code": code, "execution_context": "server"}) {
				t.Fatal(job)
			}
			state := keyDVC(req)
			state["generation"], state["state"] = gen, tc.stage
			sendDVC(t, w, dState, state)
			sendDVC(t, w, dPing, object{"generation": gen, "nonce": m.Instance})
			receiveDVC(t, w, dPong)
			snap := r.snapshot(id)
			key, _ := snap["request_id"].(string)
			if !dvcUUID(key) || snap["status"] != tc.stage {
				t.Fatal("missing public operation before disconnect", snap)
			}
			retry := func(code string) object {
				return r.invoke(t.Context(), "execute_code_operation", object{"code": code, "request_id": key, "wait_timeout_ms": json.Number("0")})
			}
			check := func(want string) {
				t.Helper()
				got := retry(code)
				if got["operation_id"] != id || got["request_id"] != key || got["status"] != want {
					t.Fatal("operation replay", got)
				}
				if changed := retry("Результат = 43;"); changed["error"] != "request_conflict" {
					t.Fatal(changed)
				}
			}
			check(tc.stage)
			body := object{"id": id, "success": true, "data": "42", "error": nil}
			short := tc.name == "short_receipt"
			switch tc.name {
			case "caller_stopped_waiting":
				cancel()
			case "short_receipt":
				body = object{"id": id, "success": false, "error": "message_too_large", "execution_outcome": "succeeded", "result_available": false}
				directRecoveryReceipt(t, w, gen, req, body)
			default:
				stopped := dvcStopped(r)
				w.pipe.Close()
				<-stopped
			}
			out := <-done
			if out["success"] != false || out["operation_id"] != id || out["request_id"] != key {
				t.Fatal("missing recovery identifiers", out)
			}
			switch tc.name {
			case "caller_stopped_waiting":
				if out["error"] != "timeout" || out["status"] != "running" || out["lifecycle_outcome"] != "unknown" {
					t.Fatal(out)
				}
				check("running")
			case "short_receipt":
				if out["error"] != "message_too_large" || out["execution_outcome"] != "succeeded" || out["result_available"] != false ||
					out["delivery_status"] != "summary_only" || out["status"] != tc.final {
					t.Fatal(out)
				}
			default:
				if out["status"] != "unknown" || out["lifecycle_outcome"] != "unknown" || out["result_available"] != false {
					t.Fatal(out)
				}
				check("unknown")
				if got := r.status(); got["can_dispatch"] != false || got["reconciliation_operation_id"] != id {
					t.Fatal(got)
				}
				if tc.stage == "awaiting_approval" {
					body = object{"id": id, "success": false, "lifecycle_outcome": "rejected", "rejection_reason": "approval_stale"}
				}
				*m.Resume = true
				m.Attempt = uuid.NewString()
				w = localDVC(t, h)
				gen = boundDVC(t, h, w, m, keyDVC(req))
				resume := receiveDVC(t, w, dResume)
				if gen == req["origin"] || resume["generation"] != gen || !reflect.DeepEqual(keyDVC(resume), keyDVC(req)) {
					t.Fatal(resume)
				}
			}
			if !short {
				directRecoveryReceipt(t, w, gen, req, body)
			}
			readyDVC(t, h, w, gen)
			if origin := req["origin"].(string); origin != gen {
				if stale := r.invokeOn(ctx, "execute_code", object{"code": code}, origin); stale["error"] != "consumer_changed" {
					t.Fatal("stale generation", stale)
				}
			}
			check(tc.final)
			got := r.invoke(t.Context(), "get_operation_by_request_id", object{"request_id": key})
			if got["operation_id"] != id || got["execution_outcome"] != tc.final || got["ack_pending"] == true || got["result_available"] != !short {
				t.Fatal(got)
			}
			if short {
				if got["delivery_status"] != "summary_only" || got["result_unavailable_reason"] != "message_too_large" {
					t.Fatal(got)
				}
			} else {
				delete(body, "id")
				if !reflect.DeepEqual(got["result"], body) {
					t.Fatal(got)
				}
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM operations", 1)
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NOT NULL", 1)
		})
	}
}

func directRecoveryReceipt(t *testing.T, w *dvcWire, gen string, req, body object) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	out := keyDVC(req)
	out["generation"], out["body"], out["digest"] = gen, body, fmt.Sprintf("%x", sha256.Sum256(raw))
	sendDVC(t, w, dResult, out)
	ack := receiveDVC(t, w, dAck)
	if ack["digest"] != out["digest"] || ack["operation_id"] != req["operation_id"] || ack["generation"] != gen {
		t.Fatal(ack)
	}
}
