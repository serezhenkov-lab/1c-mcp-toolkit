package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpterminal"
)

func rdpKey(t *testing.T) string {
	t.Helper()
	v, e := uuid.NewV7()
	if e != nil {
		t.Fatal(e)
	}
	return v.String()
}
func rdpInput(args object) json.RawMessage { v, _ := json.Marshal(args); return v }
func taggedDVC(t *testing.T, h *dvcHub, tag pluginTag) *dvcWire {
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer a.Close()
		h.serve(context.WithValue(t.Context(), pluginKey{}, tag), a)
	}()
	t.Cleanup(func() { b.Close(); <-done })
	return &dvcWire{pipe: b, lim: dvcMax}
}
func TestAgentProbe(t *testing.T) {
	rights := []string{"list_1c", "ensure_toolkit"}
	rig := mockRDP(t, rights, rights)
	h := testDVCHub(t)
	rig.h.dvc = h
	terminal := rig.h.terminals["lab"]
	m := testHello()
	id, disconnect := rig.connect(t, 7)
	s := terminal.current(id, "ensure_toolkit")
	j := agentJob{session: id, channel: m.Channel, target: strings.Repeat("c", 64), loginHash: rdplink.Fingerprint([]byte("Tester"))}
	check := func(j agentJob, want string) {
		t.Helper()
		if _, _, v := terminal.route(s, j); v != want {
			t.Fatal(v, want)
		}
	}
	check(j, "absent")
	w := taggedDVC(t, h, pluginTag{7})
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	check(j, "no_delegation")
	p := agentProbe{Target: j.target, Binding: m.Binding, Database: m.DB, Principal: m.Principal, LoginHash: j.loginHash}
	cfg := rig.h.cfg.AgentTerminals["lab"]
	cfg.Probes = map[string]agentProbe{m.Channel: p}
	rig.h.cfg.AgentTerminals["lab"] = cfg
	check(j, "ready_for_probe")
	wrong := j
	wrong.target = "foreign"
	check(wrong, "conflict")
	wrong = j
	wrong.loginHash = rdplink.Fingerprint([]byte("Other"))
	check(wrong, "conflict")
	wrong = j
	wrong.session = uuid.NewString()
	check(wrong, "unverified")
	another := *s
	another.tag = pluginTag{}
	if _, _, v := terminal.route(&another, j); v != "unverified" {
		t.Fatal("missing tag")
	}
	another.tag = pluginTag{8}
	if _, _, v := terminal.route(&another, j); v != "wrong_connection" {
		t.Fatal("foreign connection")
	}
	for _, bad := range []string{"database", "principal", "binding"} {
		changed := p
		switch bad {
		case "database":
			changed.Database = strings.Repeat("b", 64)
		case "principal":
			changed.Principal = uuid.NewString()
		case "binding":
			changed.Binding = uuid.NewString()
		}
		cfg.Probes[j.channel] = changed
		check(j, "conflict")
	}
	cfg.Probes[j.channel] = p
	for _, answer := range []string{"42", "41", "disconnected"} {
		done := make(chan string, 1)
		go func() { done <- terminal.probe(t.Context(), s, &j) }()
		req := receiveDVC(t, w, dRequest)
		if !strings.Contains(string(rdpInput(req)), "ВЫБРАТЬ 42 КАК Ответ") {
			t.Fatal("unexpected delegated read")
		}
		want := "ready"
		if answer == "41" {
			want = "read_failed"
		}
		if answer == "disconnected" {
			disconnect()
			want = "unverified"
		}
		resultDVC(t, w, gen, req, answer)
		if got := <-done; got != want {
			t.Fatal(answer, got, want)
		}
		if answer == "42" {
			receipt := j
			receipt.ready = "ready"
			if terminal.readiness(receipt) != "ready" {
				t.Fatal("fresh receipt lost")
			}
			receipt.generation = uuid.NewString()
			if terminal.readiness(receipt) != "unverified" {
				t.Fatal("stale receipt")
			}
		}
		readyDVC(t, h, w, gen)
	}
	for _, raw := range []string{`{"success":false,"data":[{"Ответ":42}]}`, `{"success":true,"data":[{"Ответ":42},{"Ответ":42}]}`, `{"success":true,"data":[{"Ответ":42,"extra":"x"}]}`, `{"success":true,"data":[{"Ответ":42.1}]}`} {
		var r object
		_ = json.Unmarshal([]byte(raw), &r)
		if validProbeResult(r) {
			t.Fatal("invalid success")
		}
	}
}

func TestAgentLaunchPrivacy(t *testing.T) {
	rights := []string{"list_1c", "start_1c", "ensure_toolkit"}
	rig := mockRDP(t, rights, rights)
	rig.h.dvc = testDVCHub(t)
	dir := t.TempDir()
	opt := rig.h.cfg.AgentTerminals["lab"]
	opt.Projects = map[string]string{"fixture": dir}
	rig.h.cfg.AgentTerminals["lab"] = opt
	term := rig.h.terminals["lab"]
	const secret = "fixture +%А"
	const registry = `{"databases":[{"id":"test","aliases":["shared"],"type":"server","server":"lab","ref":"sample","user":"Tester","password":"fixture +%А","toolkit":{"terminal":"lab","channel":"test-a","mode":"dvc"}},{"id":"extra","aliases":["shared"],"type":"server","server":"lab","ref":"sample","user":"Second","password":"only_local"}]}`
	if os.WriteFile(filepath.Join(dir, ".v8-project.json"), []byte(registry), 0600) != nil {
		t.Fatal("fixture")
	}
	target := rdplaunch.Target("server", "", "lab", "sample")
	c := rdplaunch.Catalog{Databases: []rdplaunch.Database{{ID: uuid.NewString(), Target: target}}, Platforms: []rdplaunch.Platform{{Version: "8.3.27.9", Client: "1cv8"}}}
	var calls atomic.Int32
	seen := make(chan bool, 1)
	release := make(chan struct{})
	rig.serve = func(ctx context.Context, conn net.Conn, _ *rdplink.Peer) error {
		return rdplink.Serve(ctx, conn, term.caps, func() string { return "online" }, func(ctx context.Context, m string, b json.RawMessage) (json.RawMessage, error) {
			if m == "list_1c" {
				return json.Marshal(c)
			}
			if m != "ensure_toolkit" {
				return nil, rdplink.ErrDenied
			}
			calls.Add(1)
			var a rdpterminal.Action
			ok := rdplink.Decode(b, &a) == nil && a.Start != nil && a.Start.Target == target && a.Start.Password == secret && a.Start.User == "Tester" && a.Start.Channel == "test-a"
			for _, private := range []string{"only_local", "Second", ".v8-project.json", "databases", "aliases", base64.StdEncoding.EncodeToString([]byte(registry))} {
				if strings.Contains(string(b), private) {
					ok = false
				}
			}
			select {
			case seen <- ok:
			default:
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return json.Marshal(rdpterminal.Report{Operation: rdpops.Operation{ID: a.ID, Kind: m, State: rdpops.Running}})
		})
	}
	session, _ := rig.connect(t, 8)
	key := rdpKey(t)
	args := object{"session": session, "request_id": key, "project": "fixture", "database": "test"}
	start := func(ctx context.Context) object { return term.invoke(ctx, "ensure_toolkit", rdpInput(args)) }
	args["password"] = "forbidden"
	if start(t.Context())["success"] == true {
		t.Fatal("password accepted")
	}
	delete(args, "password")
	args["dbgs"] = true
	if got := start(t.Context()); got["error"] != "not_allowed" || calls.Load() != 0 {
		t.Fatal("debug launch in standard mode", got["error"])
	}
	delete(args, "dbgs")
	args["session"] = uuid.NewString()
	if start(t.Context())["success"] == true || calls.Load() != 0 {
		t.Fatal("stale launch")
	}
	args["session"] = session
	for _, check := range []struct{ db, version, want string }{
		{"missing", "", "choose_database"},
		{"shared", "", "choose_database"},
		{"test", "8.3.27.999", "choose_platform"},
	} {
		args["database"], args["version"] = check.db, check.version
		if got := start(t.Context()); got["error"] != check.want || calls.Load() != 0 {
			t.Fatal("unexpected launch or wrong selection error", check.want, got["error"])
		}
	}
	delete(args, "version")
	args["database"] = "test"
	ctx, cancel := context.WithCancel(t.Context())
	out := start(ctx)
	cancel()
	if out["success"] != true {
		t.Fatal(out)
	}
	select {
	case ok := <-seen:
		if !ok {
			t.Fatal("unexpected payload")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("launch missing")
	}
	close(release)
	eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), key, "")["state"] == "running" })
	if start(t.Context())["state"] != "running" || calls.Load() != 1 {
		t.Fatal("duplicate launch")
	}
	args["database"] = "extra"
	if start(t.Context())["success"] == true {
		t.Fatal("wrong account")
	}
	args["database"] = "test"
	args["request_id"] = rdpKey(t)
	if start(t.Context())["error"] != "target_busy" || calls.Load() != 1 {
		t.Fatal("busy target")
	}
	code, result := rig.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/call", `{"name":"rdp_task_status","arguments":{"request_id":"`+key+`"}}`)
	if code != 200 || !strings.Contains(result, "running") {
		t.Fatal("MCP status missing")
	}
	db, e := os.ReadFile(filepath.Join(rig.pc.Dir, "operations.db"))
	if e != nil {
		t.Fatal(e)
	}
	all := result + string(db) + string(rdpInput(term.monitorSnapshot())) + string(rdpInput(out))
	for _, v := range []string{secret, url.QueryEscape(secret), url.PathEscape(secret), base64.StdEncoding.EncodeToString([]byte(secret)),
		"only_local", "Tester", "Second", term.peer.Token, dir, ".v8-project.json"} {
		if strings.Contains(all, v) {
			t.Fatal("unexpected private field")
		}
	}
	if e := rig.pc.Revoke("lab"); e != nil {
		t.Fatal(e)
	}
	if start(t.Context())["success"] == true || calls.Load() != 1 {
		t.Fatal("revoked")
	}
}

func TestAgentEnsureReplayAfterProxyRestart(t *testing.T) {
	for _, debug := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "debug"}[debug], func(t *testing.T) {
			checkEnsureReplay(t, debug)
		})
	}
}
func checkEnsureReplay(t *testing.T, debug bool) {
	rights := []string{"list_1c", "ensure_toolkit"}
	mode := rdplink.Access{}
	if debug {
		mode = rdplink.Access{Mode: "development", Isolated: true}
		rights = append(rights, "debug_toolkit")
	}
	rig := mockAccess(t, rights, rights, mode, mode)
	rig.h.dvc = testDVCHub(t)
	dir := t.TempDir()
	const registry = `{"databases":[{"id":"test","type":"server","server":"lab","ref":"sample","user":"Tester","toolkit":{"terminal":"lab","channel":"test-a","mode":"dvc"}}]}`
	if err := os.WriteFile(filepath.Join(dir, ".v8-project.json"), []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	opt := rig.h.cfg.AgentTerminals["lab"]
	opt.Projects = map[string]string{"fixture": dir}
	rig.h.cfg.AgentTerminals["lab"] = opt
	target := rdplaunch.Target("server", "", "lab", "sample")
	database := rdplaunch.Database{ID: uuid.NewString(), Target: target}
	catalog := rdplaunch.Catalog{Databases: []rdplaunch.Database{database}, Platforms: []rdplaunch.Platform{{Version: "8.3.27.9", Client: "1cv8"}}}
	key := rdpKey(t)
	var launches atomic.Int32
	var dialog, wrongReceipt, lostServer atomic.Bool
	caps := mode.Handshake(rig.h.terminals["lab"].caps, false)
	rig.serve = func(ctx context.Context, conn net.Conn, _ *rdplink.Peer) error {
		return rdplink.Serve(ctx, conn, caps, func() string { return "online" }, func(_ context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
			switch method {
			case "list_1c":
				return json.Marshal(catalog)
			case "ensure_toolkit":
				var act rdpterminal.Action
				if rdplink.Decode(raw, &act) != nil || act.Start == nil || act.Start.Debug != debug {
					return nil, rdplink.ErrDenied
				}
				launches.Add(1)
			case "task_status":
				var id string
				if json.Unmarshal(raw, &id) != nil || id != key {
					return nil, rdplink.ErrDenied
				}
			default:
				return nil, rdplink.ErrDenied
			}
			report := rdpterminal.Report{
				Operation: rdpops.Operation{ID: key, Kind: "ensure_toolkit", State: rdpops.Running},
				Process:   &rdplaunch.Status{PID: 1234, State: "running", Window: true},
			}
			if debug && !lostServer.Load() {
				report.Process.Debug = "ready"
			}
			if dialog.Load() {
				report.Process.Dialog = true
				report.Operation.State = rdpops.Waiting
			}
			if wrongReceipt.Load() {
				report.Operation.ID = "wrong"
			}
			return json.Marshal(report)
		})
	}
	session, disconnect := rig.connect(t, 3)
	ensure := func(id, registration string) object {
		return rig.h.terminals["lab"].invoke(t.Context(), "ensure_toolkit", rdpInput(object{
			"session": session, "request_id": id, "project": "fixture", "database": "test", "registration": registration, "dbgs": debug,
		}))
	}
	if got := ensure(key, database.ID); got["success"] != true {
		t.Fatal(got)
	}
	eventuallyAgent(t, func() bool {
		return rig.h.terminals["lab"].taskStatus(t.Context(), key, "")["state"] == "running"
	})
	disconnect()
	rig.h.close()

	// The first confirmed binding is now available for the owner's opt-in.
	h := testDVCHub(t)
	m := testHello()
	opt.Probes = map[string]agentProbe{m.Channel: {Target: target, Binding: m.Binding, Database: m.DB, Principal: m.Principal, LoginHash: rdplink.Fingerprint([]byte("Tester"))}}
	cfg := rig.h.cfg
	cfg.AgentTerminals["lab"] = opt
	restarted, err := agentsWithProfile(t.Context(), cfg, h, rig.pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.close)
	rig.h = restarted
	term := restarted.terminals["lab"]
	session, _ = rig.connect(t, 5)
	w := taggedDVC(t, h, pluginTag{5})
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	term.pollReceipts()
	other, _ := rig.connect(t, 6)
	if got := term.taskStatus(t.Context(), key, ""); got["state"] != "running" || got["toolkit"] == "ready" {
		t.Fatal("background status cannot confirm readiness", got)
	}
	if got := ensure(rdpKey(t), database.ID); got["error"] != "target_busy" {
		t.Fatal("lost reservation", got)
	}
	if got := ensure(key, ""); got["error"] != "request_conflict" {
		t.Fatal("different selection accepted", got)
	}
	dialog.Store(true)
	if got := ensure(key, database.ID); got["state"] != "waiting_user" || got["toolkit"] == "ready" {
		t.Fatal("did not verify active client", got)
	}
	if got := term.invoke(t.Context(), "task_status", rdpInput(object{"session": session, "request_id": key, "wait_ms": 2000})); got["wait_result"] != "waiting_user" {
		t.Fatal("dialog not reported after restart", got)
	}
	dialog.Store(false)
	if debug {
		lostServer.Store(true)
		if got := ensure(key, database.ID); got["toolkit"] == "ready" || launches.Load() != 1 {
			t.Fatal("lost dbgs", got["toolkit"])
		}
		lostServer.Store(false)
	}
	for _, method := range []string{"ensure", "status", "wait"} {
		done := make(chan object, 1)
		go func() {
			switch method {
			case "wait":
				done <- term.invoke(t.Context(), "task_status", rdpInput(object{"session": session, "request_id": key, "wait_ms": 5000}))
			case "status":
				done <- term.taskStatus(t.Context(), key, session)
			default:
				done <- ensure(key, database.ID)
			}
		}()
		req := receiveDVC(t, w, dRequest)
		if !strings.Contains(string(rdpInput(req)), "ВЫБРАТЬ 42 КАК Ответ") {
			t.Fatal("unexpected delegated read")
		}
		if method != "ensure" {
			// A prior ready result must not leak into overlapping checks,
			// including the same peer connected via a different mstsc.
			for _, id := range []string{session, other, ""} {
				if concurrent := term.taskStatus(t.Context(), key, id); concurrent["toolkit"] == "ready" {
					t.Error("reused old receipt during a probe", concurrent)
				}
			}
		}
		resultDVC(t, w, gen, req, "42")
		got := <-done
		if method == "wait" && got["wait_result"] != "toolkit_ready" {
			t.Fatal("missing readiness from delegated probe", got)
		}
		report, ok := got["execution"].(rdpterminal.Report)
		if got["request_id"] != key || got["state"] != "running" || got["toolkit"] != "ready" || !ok || report.Process == nil || report.Process.PID != 1234 || launches.Load() != 1 {
			t.Fatal("expected one launch and a fresh probe", got, launches.Load())
		}
		readyDVC(t, h, w, gen)
	}
	wrongReceipt.Store(true)
	if got := term.taskStatus(t.Context(), key, session); got["verified"] != false || got["toolkit"] == "ready" {
		t.Fatal("unconfirmed process", got)
	}
	if got := term.taskStatus(t.Context(), key, ""); got["toolkit"] == "ready" {
		t.Fatal("reused cached readiness after a failed check", got)
	}
}

func TestAgentDemoReconnect(t *testing.T) {
	rights := []string{"run_task", "stop_process", "list_processes"}
	rig := mockRDP(t, rights, rights)
	term := rig.h.terminals["lab"]
	id, disconnect := rig.connect(t, 3)
	key := rdpKey(t)
	run := func(id string, count int) object {
		return term.invoke(t.Context(), "run_task", rdpInput(object{"session": id, "request_id": key, "task": "demo_bat", "count": count}))
	}
	if out := run(id, 10); out["success"] != true {
		t.Fatal(out)
	}
	eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), key, "")["state"] == "running" })
	if run(id, 9)["error"] != "request_conflict" {
		t.Fatal("changed key accepted")
	}
	disconnect()
	if run(id, 10)["success"] == true {
		t.Fatal("revived old session")
	}
	if term.taskStatus(t.Context(), key, "")["success"] != true {
		t.Fatal("local receipt")
	}
	next, _ := rig.connect(t, 4)
	list := term.invoke(t.Context(), "list_processes", rdpInput(object{"session": next}))
	if strings.Count(string(rdpInput(list)), key) != 1 {
		t.Fatal("process count", list)
	}
	if run(next, 10)["success"] != true {
		t.Fatal("status by original id")
	}
	stop := rdpKey(t)
	out := term.invoke(t.Context(), "stop_process", rdpInput(object{"session": next, "launch_id": key, "request_id": stop}))
	if out["success"] != true {
		t.Fatal(out)
	}
	eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), stop, "")["state"] == "succeeded" })
	term.pollReceipts()
	state := term.taskStatus(t.Context(), key, "")
	if !strings.Contains(string(rdpInput(state)), "stopped") {
		t.Fatal(state)
	}
}
