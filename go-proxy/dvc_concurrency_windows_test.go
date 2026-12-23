package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestDVCConcurrentClaims(t *testing.T) {
	for _, same := range []bool{false, true} {
		label := "distinct owners"
		if same {
			label = "same binding"
		}
		t.Run(label, func(t *testing.T) {
			h := testDVCHub(t)
			const n = 12
			start := make(chan struct{})
			sent := make(chan error, n)
			peers := make([]*dvcWire, n)
			claims := make([]dvcHello, n)
			for i := range peers {
				peers[i] = localDVC(t, h)
				claims[i] = testHello()
				if same {
					claims[i].Binding = claims[0].Binding
					claims[i].Principal = claims[0].Principal
				}
				go func() { <-start; sent <- peers[i].send(dHello, claims[i]) }()
			}
			close(start)
			for range peers {
				if err := <-sent; err != nil {
					t.Fatal(err)
				}
			}
			var winner *dvcWire
			var gen string
			for i, w := range peers {
				kind, raw, err := w.read(time.Now().Add(5 * time.Second))
				var msg object
				if err != nil || dvcDecode(raw, &msg) != nil {
					t.Fatal("handshake", err)
				}
				if kind == dWelcome {
					if winner != nil || msg["binding_id"] != claims[i].Binding || msg["attempt"] != claims[i].Attempt {
						t.Fatal("duplicate or misrouted welcome")
					}
					winner = w
					gen = msg["generation"].(string)
					sendDVC(t, w, dBound, object{"generation": gen, "proxy_id": h.proxy, "binding_id": claims[i].Binding})
					continue
				}
				want := "access_denied"
				if same {
					want = "channel_busy"
				}
				if kind != dError || msg["code"] != want {
					t.Fatal(kind, msg)
				}
			}
			if winner == nil {
				t.Fatal("no winner")
			}
			readyDVC(t, h, winner, gen)
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_binding WHERE bound=1", 1)
			r := h.routes[claims[0].Channel]
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			replies := make(chan object, n)
			gate := make(chan struct{})
			for range n {
				go func() {
					<-gate
					replies <- r.invoke(ctx, "execute_query", object{"query": "ВЫБРАТЬ 42", "request_id": "shared"})
				}()
			}
			close(gate)
			req := receiveDVC(t, winner, dRequest)
			for range n - 1 {
				got := <-replies
				if got["error"] != "channel_busy" && !(got["error"] == "operation_pending" && got["operation_id"] == req["operation_id"]) {
					t.Fatal(got)
				}
			}
			resultDVC(t, winner, gen, req, "42")
			readyDVC(t, h, winner, gen)
			if got := <-replies; got["success"] != true {
				t.Fatal(got)
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM operations", 1)
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NOT NULL", 1)
		})
	}
}

func TestDVCPreviousReplyDuringNextRequest(t *testing.T) {
	h := testDVCHub(t)
	m := testHello()
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	r := h.routes[m.Channel]
	done := make(chan object, 1)
	query := func(key string) {
		done <- r.invoke(t.Context(), "execute_query", object{"query": "ВЫБРАТЬ 42", "request_id": key})
	}
	go query("first")
	first := receiveDVC(t, w, dRequest)
	resultDVC(t, w, gen, first, "42")
	readyDVC(t, h, w, gen)
	if got := <-done; got["success"] != true {
		t.Fatal(got)
	}
	go query("second")
	second := receiveDVC(t, w, dRequest)
	if first["operation_id"] == second["operation_id"] || first["fp"] != second["fp"] {
		t.Fatal("expected distinct operations with identical parameters")
	}
	sendResultDVC(t, w, gen, first, "42")
	if got := receiveDVC(t, w, dError); got["code"] != "reconciliation_required" {
		t.Fatal(got)
	}
	if got := <-done; got["status"] != "unknown" || got["operation_id"] != second["operation_id"] || got["result"] != nil {
		t.Fatal(got)
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE request_key='second' AND state='unknown' AND result IS NULL", 1)
	dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE request_key='first' AND state='succeeded' AND result IS NOT NULL", 1)
	dispatchCount(t, h.j, "SELECT count(digest) FROM dvc_delivery", 1)
}

func TestDVCStaleResults(t *testing.T) {
	h := testDVCHub(t)
	m := testHello()
	w := localDVC(t, h)
	first := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, first)
	r := h.routes[m.Channel]
	stopped := func() <-chan struct{} {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.active.stopped
	}
	done := make(chan object, 1)
	go func() {
		done <- r.invoke(t.Context(), "execute_query", object{"query": "ВЫБРАТЬ 42", "request_id": "original"})
	}()
	req := receiveDVC(t, w, dRequest)
	closed := stopped()
	w.pipe.Close()
	<-closed
	if got := <-done; got["status"] != "unknown" {
		t.Fatal(got)
	}
	*m.Resume = true
	resume := func() string {
		t.Helper()
		m.Attempt = uuid.NewString()
		w = localDVC(t, h)
		gen := boundDVC(t, h, w, m, keyDVC(req))
		v := receiveDVC(t, w, dResume)
		if gen == first || v["origin"] != first || v["operation_id"] != req["operation_id"] {
			t.Fatal(v)
		}
		return gen
	}
	check := func(expected string) {
		t.Helper()
		snap := r.invoke(t.Context(), "get_operation_by_request_id", object{"request_id": "original"})
		if snap["status"] != expected || snap["operation_id"] != req["operation_id"] {
			t.Fatal(snap)
		}
		if expected == "unknown" && snap["result"] != nil {
			t.Fatal("stale body saved")
		}
		dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 1)
	}
	for _, field := range []string{"generation", "origin", "operation_id", "delivery_id", "fp"} {
		gen := resume()
		closed = stopped()
		bad := keyDVC(req)
		reason := "reconciliation_required"
		switch field {
		case "generation":
			gen = first
			reason = "stale_generation"
		case "fp":
			bad[field] = strings.Repeat("0", 64)
		default:
			bad[field] = uuid.NewString()
		}
		sendResultDVC(t, w, gen, bad, "stale")
		if got := receiveDVC(t, w, dError); got["code"] != reason {
			t.Fatal(field, got)
		}
		<-closed
		check("unknown")
		dispatchCount(t, h.j, "SELECT count(digest) FROM dvc_delivery", 0)
	}
	gen := resume()
	closed = stopped()
	saved := resultDVC(t, w, gen, req, "42")
	readyDVC(t, h, w, gen)
	w.pipe.Close()
	<-closed
	gen = resume()
	closed = stopped()
	sendResultDVC(t, w, gen, req, "changed")
	if got := receiveDVC(t, w, dError); got["code"] != "reconciliation_required" {
		t.Fatal(got)
	}
	<-closed
	check("succeeded")
	var digest string
	if err := h.j.db.QueryRow("SELECT digest FROM dvc_delivery").Scan(&digest); err != nil || digest != saved["digest"] {
		t.Fatal("committed digest replaced", err)
	}
	got := r.invoke(t.Context(), "execute_query", object{"query": "ВЫБРАТЬ 42", "request_id": "original"})
	if got["success"] != true || got["data"].([]any)[0].(map[string]any)["Ответ"] != "42" {
		t.Fatal(got)
	}
}
