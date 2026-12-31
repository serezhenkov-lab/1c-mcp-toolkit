package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

// The terminal is a test adapter. It invokes the shipped object module in a
// dedicated COM process and reports every call, without deduplicating jobs.
type admissionExecutor struct {
	in      io.WriteCloser
	out     *bufio.Scanner
	scripts object
}

func startAdmissionExecutor(t *testing.T, db string) *admissionExecutor {
	t.Helper()
	return startStandExecutor(t, db, false)
}

func startStandExecutor(t *testing.T, db string, rebind bool) *admissionExecutor {
	t.Helper()
	args := []string{"-NoProfile", "-File", "admission_1c.ps1", "-Database", db}
	if rebind {
		args = append(args, "-Rebind")
	}
	cmd := exec.CommandContext(t.Context(), "pwsh", args...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); cmd.Wait() })
	c := &admissionExecutor{in: in, out: bufio.NewScanner(out)}
	ready := c.read(t, "ready")
	if ready["database"] != db {
		t.Fatal("wrong demo database")
	}
	c.scripts = ready["scripts"].(object)
	if len(c.counts(t, 0)) != 0 {
		t.Fatal("unexpected prior calls")
	}
	return c
}

func (c *admissionExecutor) read(t *testing.T, kind string) object {
	t.Helper()
	if !c.out.Scan() {
		t.Fatalf("no COM response %s: %v", kind, c.out.Err())
	}
	var reply object
	if err := json.Unmarshal(c.out.Bytes(), &reply); err != nil || reply["kind"] != kind {
		t.Fatalf("invalid COM response, expected %s: %v", kind, err)
	}
	return reply
}

func (c *admissionExecutor) counts(t *testing.T, active float64) object {
	t.Helper()
	if _, err := fmt.Fprintln(c.in, "counts"); err != nil {
		t.Fatal(err)
	}
	reply := c.read(t, "counts")
	persisted := reply["persisted"].(object)
	if persisted["active"] != active || persisted["expired"] != float64(0) {
		t.Fatal("wrong independent 1C counters", persisted)
	}
	return reply["calls"].(object)
}

type admissionPeer struct {
	*admissionExecutor
	wire   *dvcWire
	gen    string
	route  *dvcRoute
	stream *admissionDVCStream
}

func openAdmissionPeer(t *testing.T, h *dvcHub, worker *admissionExecutor, name, id string) admissionPeer {
	t.Helper()
	m := testHello()
	m.Channel, m.DB = name, strings.Repeat(id, 64)
	m.Tools = append(m.Tools, "execute_code")
	m.Caps = append(m.Caps, "direct_code_v1")
	server, client := net.Pipe()
	stream := &admissionDVCStream{dvcStream: server}
	done := make(chan struct{})
	go func() { defer close(done); defer stream.Close(); h.serve(t.Context(), stream) }()
	t.Cleanup(func() { client.Close(); <-done })
	w := &dvcWire{pipe: client, lim: dvcMax}
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	route := h.routes[name]
	if route.active.lease == nil || !route.active.lease.current() {
		t.Fatal("missing live lease")
	}
	return admissionPeer{worker, w, gen, route, stream}
}

func (p admissionPeer) ping(t *testing.T) {
	t.Helper()
	nonce := uuid.NewString()
	sendDVC(t, p.wire, dPing, object{"generation": p.gen, "nonce": nonce})
	if receiveDVC(t, p.wire, dPong)["nonce"] != nonce {
		t.Fatal("stale pong")
	}
}

func (p admissionPeer) start(t *testing.T, tool string) (object, float64) {
	t.Helper()
	req := receiveDVC(t, p.wire, dRequest)
	if req["generation"] != p.gen || req["start_ms"].(float64) <= 0 {
		t.Fatal("invalid request")
	}
	job := req["job"].(object)
	if job["tool"] != tool || job["id"] != req["operation_id"] {
		t.Fatal("unexpected job")
	}
	state := keyDVC(req)
	state["generation"], state["state"] = p.gen, "accepted"
	sendDVC(t, p.wire, dState, state)
	if err := json.NewEncoder(p.in).Encode(job); err != nil {
		t.Fatal(err)
	}
	enter := p.read(t, "enter")
	if enter["id"] != job["id"] {
		t.Fatal("wrong COM operation")
	}
	state["state"] = "running"
	sendDVC(t, p.wire, dState, state)
	p.ping(t)
	return req, enter["start"].(float64)
}

func (p admissionPeer) finish(t *testing.T, h *dvcHub, req object, want float64) float64 {
	t.Helper()
	reply := p.read(t, "result")
	body := reply["body"].(object)
	if body["id"] != req["operation_id"] || body["success"] != true {
		t.Fatal("wrong COM result", body)
	}
	answer := body["data"]
	if req["job"].(object)["tool"] == "execute_query" {
		answer = answer.([]any)[0].(object)["Ответ"]
	}
	if answer != want {
		t.Fatal("wrong COM answer", answer)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp := keyDVC(req)
	resp["generation"], resp["body"], resp["digest"] = p.gen, body, digest(raw)
	sendDVC(t, p.wire, dResult, resp)
	ack := receiveDVC(t, p.wire, dAck)
	if ack["digest"] != resp["digest"] || ack["operation_id"] != resp["operation_id"] {
		t.Fatal("invalid receipt")
	}
	readyDVC(t, h, p.wire, p.gen)
	return reply["end"].(float64)
}

func (p admissionPeer) query(t *testing.T, key, q string) object {
	return p.route.invoke(t.Context(), "execute_query", object{"request_id": key, "query": q})
}

func (p admissionPeer) operation(t *testing.T, key string) object {
	return p.route.invoke(t.Context(), "execute_code_operation", object{"request_id": key, "code": p.scripts[key], "execution_context": "server", "wait_timeout_ms": json.Number("0")})
}

// Like TestAdmissionDVCTwoChannels, inject a job with one second left at the
// session input. Keep the caller alive independently of the dispatch deadline.
// The event loop reserves in SQLite, checks ownership and decides whether to
// issue the job. The retry enters through the normal route.
func (p admissionPeer) expire(t *testing.T, h *dvcHub) {
	t.Helper()
	args := object{"code": p.scripts["expired"], "execution_context": "server"}
	cmd := job{id: uuid.NewString(), tool: "execute_code", args: args, journal: h.j}
	canonical, err := json.Marshal(object{"tool": cmd.tool, "params": args})
	if err != nil {
		t.Fatal(err)
	}
	c := &dvcCall{ctx: t.Context(), deadline: time.Now().Add(time.Second), request: "expired", tool: cmd.tool,
		key: dvcKey{cmd.id, uuid.NewString(), p.gen, digest(canonical)}, done: make(chan object, 1)}
	c.command, err = json.Marshal(struct {
		Generation string `json:"generation"`
		dvcKey
		Job object `json:"job"`
	}{p.gen, c.key, cmd.wire()})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := h.j.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waits := h.j.db.Stats().WaitCount
	p.route.active.submit <- c
	synctest.Wait()
	if h.j.db.Stats().WaitCount <= waits || !time.Now().Before(c.deadline) {
		t.Fatal("reservation did not wait")
	}
	time.Sleep(time.Second)
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	p.ping(t)
	original := <-c.done
	again := p.operation(t, "expired")
	if original["error"] != startExpired || again["operation_id"] != cmd.id || again["error"] != startExpired ||
		again["execution_outcome"] != "not_dispatched" {
		t.Fatal(original, again)
	}
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest=''", 1)
	p.ping(t)
	if p.stream.requests.Load() != 0 || len(p.counts(t, 0)) != 0 {
		t.Fatal("expired request issued")
	}
	t.Log("expired before dispatch: last second, DVC Requests=0, COM calls=0")
}

func TestAdmissionDVC1C(t *testing.T) {
	if os.Getenv("TOOLKIT_ADMISSION_1C") != "1" {
		t.Skip("requires the disposable Windows 1C demo stand")
	}
	alpha := startAdmissionExecutor(t, "qa1")
	beta := startAdmissionExecutor(t, "qa2")
	synctest.Test(t, func(t *testing.T) {
		h := testDVCHub(t)
		a := openAdmissionPeer(t, h, alpha, "counter-a", "a")
		b := openAdmissionPeer(t, h, beta, "counter-b", "b")
		a.expire(t, h)
		b.ping(t)
		queued := a.operation(t, "active")
		req, start := a.start(t, "execute_code")
		if queued["operation_id"] != req["operation_id"] {
			t.Fatal(queued)
		}
		pending := make(chan object, 1)
		go func() { pending <- a.query(t, "waiting", "ВЫБРАТЬ 85 КАК Ответ") }()
		synctest.Wait()
		if !a.route.occupied.Load() {
			t.Fatal("no DVC slot in use")
		}
		if refused := a.query(t, "overflow", "ВЫБРАТЬ 87 КАК Ответ"); refused["error"] != "channel_busy" {
			t.Fatal(refused)
		}
		if status := a.route.invoke(t.Context(), "get_channel_status", object{}); status["can_dispatch"] != false || status["reason"] != "channel_busy" {
			t.Fatal(status)
		}
		if status := a.route.invoke(t.Context(), "get_operation", object{"operation_id": req["operation_id"]}); status["status"] != "running" {
			t.Fatal(status)
		}
		if same := a.operation(t, "active"); same["operation_id"] != req["operation_id"] || same["status"] != "running" {
			t.Fatal(same)
		}
		a.ping(t)
		other := make(chan object, 1)
		go func() { other <- b.query(t, "other", "ВЫБРАТЬ 85 КАК Ответ") }()
		second, started := b.start(t, "execute_query")
		finished := b.finish(t, h, second, 85)
		if got := <-other; got["success"] != true {
			t.Fatal(got)
		}
		// Hold the reply beyond the start deadline without closing the transport.
		for elapsed := time.Duration(0); elapsed <= startBudget; elapsed += 5 * time.Second {
			time.Sleep(5 * time.Second)
			a.ping(t)
			b.ping(t)
		}
		if got := <-pending; got["error"] != "channel_busy" {
			t.Fatal(got)
		}
		if same := a.operation(t, "active"); same["operation_id"] != req["operation_id"] || same["status"] != "running" {
			t.Fatal(same)
		}
		end := a.finish(t, h, req, 90000000)
		if !(start <= started && finished <= end) {
			t.Fatal("COM calls did not overlap")
		}
		same := a.operation(t, "active")
		if same["status"] != "succeeded" || same["operation_id"] != req["operation_id"] {
			t.Fatal(same)
		}
		answer, err := json.Marshal(same["result"].(object)["data"])
		if err != nil || string(answer) != "90000000" {
			t.Fatal(same, err)
		}
		a.ping(t)
		b.ping(t)
		x, y := a.counts(t, 1), b.counts(t, 0)
		if len(x) != 1 || len(y) != 1 || x[req["operation_id"].(string)] != float64(1) || y[second["operation_id"].(string)] != float64(1) ||
			a.stream.requests.Load() != 1 || b.stream.requests.Load() != 1 {
			t.Fatal("duplicate or missing execution", x, y)
		}
		dispatchCount(t, h.j, "SELECT count(*) FROM operations", 3)
		dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE length(digest)=64", 2)
		t.Logf("A: %.0f ms, B: %.0f ms, B within A, DVC Requests=1/1, COM calls=1/1, 1C counters active/expired=1/0, busy status and retry OK", end-start, finished-started)

		// Each database has an independent counter. B has so far only
		// executed a query. Exercise synchronous code and replay the same
		// job through the operation endpoint with the reserved key.
		code := b.scripts["active"].(string)
		direct := make(chan object, 1)
		go func() { direct <- b.route.invoke(t.Context(), "execute_code", object{"code": code}) }()
		req, _ = b.start(t, "execute_code")
		id := req["operation_id"].(string)
		b.finish(t, h, req, 90000000)
		got := <-direct
		if got["success"] != true || fmt.Sprint(got["data"]) != "90000000" {
			t.Fatal(got)
		}
		key, _ := got["request_id"].(string)
		if !dvcUUID(key) || got["operation_id"] != id {
			t.Fatal("no public key")
		}
		replay := b.route.invoke(t.Context(), "execute_code_operation", object{"request_id": key, "code": strings.TrimSpace(code)})
		if replay["operation_id"] != id || replay["status"] != "succeeded" {
			t.Fatal(replay)
		}
		b.ping(t)
		if calls := b.counts(t, 1); len(calls) != 2 || calls[id] != float64(1) || b.stream.requests.Load() != 2 {
			t.Fatal("direct execution or retry count", calls)
		}
		dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE length(digest)=64", 3)
		t.Log("B: direct server code=90000000, operation replay, one dispatch, one COM call, 1C counters active/expired=1/0")
	})
}
