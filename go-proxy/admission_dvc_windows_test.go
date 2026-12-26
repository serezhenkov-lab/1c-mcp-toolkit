package main

import (
	"encoding/binary"
	"encoding/json"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

// Count actual attempts to write the first fragment of a Request, including
// failed writes. This is independent of the operation and receipt journals.
type admissionDVCStream struct {
	dvcStream
	requests atomic.Int32
}

func (s *admissionDVCStream) Write(p []byte) (int, error) {
	if len(p) >= 24 && p[5] == dRequest && binary.BigEndian.Uint32(p[16:20]) == 0 {
		s.requests.Add(1)
	}
	return s.dvcStream.Write(p)
}

func TestAdmissionDVCTwoChannels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := testDVCHub(t)
		type peer struct {
			wire   *dvcWire
			gen    string
			route  *dvcRoute
			stream *admissionDVCStream
		}
		connect := func(name, db string) peer {
			m := testHello()
			m.Channel, m.DB = name, strings.Repeat(db, 64)
			m.Tools = append(m.Tools, "execute_code")
			server, client := net.Pipe()
			stream := &admissionDVCStream{dvcStream: server}
			done := make(chan struct{})
			go func() { defer close(done); defer stream.Close(); h.serve(t.Context(), stream) }()
			t.Cleanup(func() { client.Close(); <-done })
			w := &dvcWire{pipe: client, lim: dvcMax}
			gen := boundDVC(t, h, w, m, nil)
			readyDVC(t, h, w, gen)
			return peer{w, gen, h.routes[name], stream}
		}
		a, b := connect("admission-a", "a"), connect("admission-b", "b")
		// A Pong is a barrier on the actual ordered stream. An unexpected
		// Request (including a duplicate) will fail receiveDVC here.
		ping := func(p peer) {
			nonce := uuid.NewString()
			sendDVC(t, p.wire, dPing, object{"generation": p.gen, "nonce": nonce})
			if receiveDVC(t, p.wire, dPong)["nonce"] != nonce {
				t.Fatal("stale heartbeat")
			}
		}

		// Inject at the normal unbuffered submit channel. Represent the last
		// second of the start budget, with the only SQLite connection busy.
		// Reservation starts on time and finishes exactly at the boundary.
		s := a.route.active
		id := uuid.NewString()
		deadline := time.Now().Add(time.Second)
		// Keep the caller alive to isolate the post-reservation wire check.
		ctx := t.Context()
		code := "Результат = 85;"
		args := object{"code": code, "execution_context": "server"}
		fingerprint, err := json.Marshal(object{"tool": "execute_code", "params": args})
		if err != nil {
			t.Fatal(err)
		}
		c := &dvcCall{ctx: ctx, deadline: deadline, request: "expired", tool: "execute_code",
			key: dvcKey{id, uuid.NewString(), s.gen, digest(fingerprint)}, done: make(chan object, 1), reserved: make(chan string, 1)}
		cmd := job{id: id, tool: c.tool, args: args, journal: h.j}
		c.command, err = json.Marshal(struct {
			Generation string `json:"generation"`
			dvcKey
			Job object `json:"job"`
		}{s.gen, c.key, cmd.wire()})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := h.j.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		waits := h.j.db.Stats().WaitCount
		s.submit <- c
		synctest.Wait()
		if h.j.db.Stats().WaitCount <= waits || ctx.Err() != nil {
			t.Fatal("reservation did not wait before the deadline")
		}
		time.Sleep(time.Second)
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		if why := <-c.reserved; why != "" {
			t.Fatal(why)
		}
		ping(a)
		if got := <-c.done; got["error"] != startExpired {
			t.Fatal(got)
		}
		submit := func(key string) object {
			return a.route.invoke(t.Context(), "execute_code_operation", object{"request_id": key, "code": code, "wait_timeout_ms": json.Number("0")})
		}
		if got := submit("expired"); got["operation_id"] != id || got["error"] != startExpired || got["execution_outcome"] != "not_dispatched" {
			t.Fatal(got)
		}
		ping(a)
		dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest=''", 1)
		if n := a.stream.requests.Load(); n != 0 {
			t.Fatalf("expired command reached wire %d times", n)
		}

		// The submitting client returns before ACK. The terminal has one
		// execution entry point and receives only one Request for this ID.
		first := submit("running")
		req := receiveDVC(t, a.wire, dRequest)
		if first["operation_id"] != req["operation_id"] || req["start_ms"] != float64(startBudget.Milliseconds()) || req["generation"] != a.gen {
			t.Fatal(first, req)
		}
		event := keyDVC(req)
		event["generation"], event["state"] = a.gen, "accepted"
		sendDVC(t, a.wire, dState, event)
		event["state"] = "running"
		sendDVC(t, a.wire, dState, event)
		ping(a)
		running := func(contact string) {
			t.Helper()
			if status := a.route.invoke(t.Context(), "get_channel_status", object{}); status["can_dispatch"] != false || status["reason"] != "channel_busy" || status["link"] != "online" {
				t.Fatal(status)
			} else if status["form_contact"].(object)["state"] != contact || status["transport_contact"].(object)["state"] != "fresh" {
				t.Fatal("transport heartbeat confused with form activity", status)
			}
			if status := a.route.invoke(t.Context(), "get_operation", object{"operation_id": req["operation_id"]}); status["status"] != "running" {
				t.Fatal(status)
			}
			if same := submit("running"); same["operation_id"] != req["operation_id"] || same["status"] != "running" {
				t.Fatal(same)
			}
		}
		// DVC admits one waiter on the busy route. Additional submissions
		// must fail without consuming the other route's five-second window.
		waiting := make(chan object, 1)
		go func() { waiting <- submit("waiting") }()
		synctest.Wait()
		if !a.route.occupied.Load() {
			t.Fatal("missing DVC waiter")
		}
		if got := submit("overflow"); got["error"] != "channel_busy" {
			t.Fatal(got)
		}
		running("fresh")
		other := make(chan object, 1)
		go func() {
			other <- b.route.invoke(t.Context(), "execute_query", object{"query": "ВЫБРАТЬ 85 КАК Ответ", "request_id": "other"})
		}()
		second := receiveDVC(t, b.wire, dRequest)
		if second["generation"] != b.gen || second["job"].(object)["tool"] != "execute_query" {
			t.Fatal(second)
		}
		resultDVC(t, b.wire, b.gen, second, "85")
		readyDVC(t, h, b.wire, b.gen)
		if got := <-other; got["success"] != true || got["data"].([]any)[0].(object)["Ответ"] != "85" || !a.route.occupied.Load() {
			t.Fatal(got)
		}

		// Keep both real event loops connected beyond the original start
		// deadline. Transport heartbeats are not a second execution signal.
		for elapsed := time.Duration(0); elapsed <= startBudget; elapsed += 5 * time.Second {
			time.Sleep(5 * time.Second)
			ping(a)
			ping(b)
		}
		if got := <-waiting; got["error"] != "channel_busy" {
			t.Fatal(got)
		}
		running("stale")
		resultDVC(t, a.wire, a.gen, req, "85")
		readyDVC(t, h, a.wire, a.gen)
		if same := submit("running"); same["status"] != "succeeded" || same["operation_id"] != req["operation_id"] {
			t.Fatal(same)
		}
		ping(a)
		ping(b)
		if x, y := a.stream.requests.Load(), b.stream.requests.Load(); x != 1 || y != 1 {
			t.Fatalf("unexpected wire submissions: A=%d B=%d", x, y)
		}
		dispatchCount(t, h.j, "SELECT count(*) FROM operations", 3)
		dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE state='succeeded' AND event_seq=2", 1)
		dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE length(digest)=64", 2)
	})
}
