package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpterminal"
)

func TestAgentWaitForLaunch(t *testing.T) {
	rights := []string{"run_task", "list_processes", "stop_process"}
	rig := mockRDP(t, rights, rights)
	term := rig.h.terminals["lab"]
	sid, disconnect := rig.connect(t, 2)
	key := rdpKey(t)
	wait := func(ctx context.Context, ms int) object {
		return term.invoke(ctx, "task_status", rdpInput(object{"session": sid, "request_id": key, "wait_ms": ms}))
	}
	for _, n := range []int{-1, 0, 5001} {
		if wait(t.Context(), n)["error"] != "invalid_params" {
			t.Fatal("bad timeout accepted")
		}
	}
	if term.invoke(t.Context(), "task_status", rdpInput(object{"request_id": key, "wait_ms": 1}))["error"] != "invalid_params" {
		t.Fatal("wait without session")
	}
	run := rdpInput(object{"session": sid, "request_id": key, "task": "demo_bat", "count": 2})
	if term.invoke(t.Context(), "run_task", run)["success"] != true {
		t.Fatal("launch failed")
	}
	eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), key, sid)["state"] == "running" })
	if got := wait(t.Context(), 80); got["wait_result"] != "timeout" || got["state"] != "running" {
		t.Fatal(got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := wait(ctx, 5000); got["wait_result"] != "cancelled" {
		t.Fatal(got)
	}
	code, body := rig.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/call",
		`{"name":"rdp_task_status","arguments":{"session":"`+sid+`","request_id":"`+key+`","wait_ms":5000}}`)
	if code != 200 || !strings.Contains(body, "finished") || !strings.Contains(body, "succeeded") {
		t.Fatal(code, body)
	}
	disconnect()
	if got := wait(t.Context(), 20); got["error"] != "stale_or_unavailable_session" {
		t.Fatal("stale session", got)
	}
	rig.h.close()
	restarted, err := agentsWithProfile(t.Context(), rig.h.cfg, nil, rig.pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.close)
	rig.h = restarted
	term = restarted.terminals["lab"]
	v, ok := term.taskStatus(t.Context(), key, "")["execution"].(rdpterminal.Report)
	if !ok || v.Task == nil || v.Task.State != "succeeded" || v.Task.PID != 0 || v.Task.Rows != 2 || len(v.Task.SHA256) != 64 {
		t.Fatal("lost completion or reused PID", v)
	}
	sid, _ = rig.connect(t, 3)
	replay := term.invoke(t.Context(), "run_task", rdpInput(object{"session": sid, "request_id": key, "task": "demo_bat", "count": 2}))
	if replay["state"] != "succeeded" || strings.Contains(string(rdpInput(replay)), `"pid"`) ||
		!strings.Contains(string(rdpInput(replay)), v.Task.SHA256) {
		t.Fatal("completion lost on replay", replay)
	}
}

type dropProcessReply struct {
	net.Conn
	method  string
	dropped atomic.Bool
}

func (c *dropProcessReply) Write(p []byte) (int, error) {
	if strings.Contains(string(p), `"method":"`+c.method+`"`) && c.dropped.CompareAndSwap(false, true) {
		c.Close()
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

// The real built-in report runs under the local test account. Only the
// in-memory channel is interrupted, after the agent has performed the action.
func TestAgentLostProcessReplies(t *testing.T) {
	rights := []string{"run_task", "list_processes", "stop_process"}
	rig := mockRDP(t, rights, rights)
	term := rig.h.terminals["lab"]
	registerCut := func(method string) {
		rig.serve = func(ctx context.Context, c net.Conn, peer *rdplink.Peer) error {
			return rig.svc.Serve(ctx, &dropProcessReply{Conn: c, method: method}, peer)
		}
	}
	registerCut("run_task")
	sid, disconnect := rig.connect(t, 54)
	key, stopKey := rdpKey(t), rdpKey(t)
	run := func(id string) object {
		return term.invoke(t.Context(), "run_task", rdpInput(object{"session": sid, "request_id": id, "task": "demo_bat", "count": 30}))
	}
	stop := func() object {
		return term.invoke(t.Context(), "stop_process", rdpInput(object{"session": sid, "request_id": stopKey, "launch_id": key}))
	}
	if v := run(key); v["success"] != true {
		t.Fatal(v)
	}
	eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), key, "")["state"] == "unknown" })
	disconnect()
	registerCut("stop_process")
	sid, disconnect = rig.connect(t, 55)
	if run(rdpKey(t))["error"] != "target_busy" {
		t.Fatal("second launch permitted after lost acknowledgement")
	}
	if got := run(key); got["state"] != "unknown" && got["state"] != "running" {
		t.Fatal("unexpected replay", got)
	}
	active := func() []rdpterminal.Report {
		out := term.invoke(t.Context(), "list_processes", rdpInput(object{"session": sid}))
		list, ok := out["data"].([]rdpterminal.Report)
		if !ok {
			t.Fatal(out)
		}
		return list
	}
	rows := active()
	if len(rows) != 1 || rows[0].Operation.ID != key || rows[0].Task == nil || rows[0].Task.PID == 0 {
		t.Fatal("expected exactly one owned process", rows)
	}
	eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), key, sid)["state"] == "running" })
	stale, err := rig.h.ledger.Get(term.peer.PairID(), key)
	if err != nil || stale.State != rdpops.Running {
		t.Fatal(err, stale)
	}
	if got := stop(); got["success"] != true {
		t.Fatal(got)
	}
	eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), stopKey, "")["state"] == "unknown" })
	disconnect()
	// Both in-memory caches disappear before the next status call.
	rig.h.close()
	rig.svc.Close()
	rig.svc, err = rdpterminal.Open(rig.term, &rig.paused)
	if err != nil {
		t.Fatal(err)
	}
	rig.serve = rig.svc.Serve
	h, err := agentsWithProfile(t.Context(), rig.h.cfg, nil, rig.pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.close)
	rig.h, term = h, h.terminals["lab"]
	sid, _ = rig.connect(t, 56)
	term.pollReceipts()
	got := term.invoke(t.Context(), "task_status", rdpInput(object{"session": sid, "request_id": key, "wait_ms": 1500}))
	v, ok := got["execution"].(rdpterminal.Report)
	if got["state"] != "failed" || got["wait_result"] != "finished" || !ok || v.Task == nil ||
		v.Task.State != "stopped" || v.Task.Code == nil || *v.Task.Code != 20 || v.Task.PID != 0 {
		t.Fatal("stopped outcome lost", got)
	}
	// A refresh that already held an old snapshot cannot overwrite a receipt.
	if late := term.refresh(t.Context(), term.current(sid, "task_status"), stale); late["state"] != "failed" || late["reason"] != nil {
		t.Fatal("late reader downgraded completion", late)
	}
	if stop()["state"] != "succeeded" || run(key)["state"] != "failed" || len(active()) != 0 {
		t.Fatal("replayed an effect")
	}
	if ops, e := h.ledger.Pending(term.peer.PairID()); e != nil || len(ops) != 0 {
		t.Fatal("pending operations", ops, e)
	}
}

func TestAgentWaitDuringRefresh(t *testing.T) {
	rights := []string{"list_1c", "start_1c"}
	rig := mockRDP(t, rights, rights)
	term := rig.h.terminals["lab"]
	key, owner := rdpKey(t), term.peer.PairID()
	if _, _, err := rig.h.ledger.Reserve(owner, key, "start_1c", rdpops.Hash("db"), rdpops.Hash("request")); err != nil {
		t.Fatal(err)
	}
	op, err := rig.h.ledger.Update(owner, key, rdpops.Running)
	if err != nil {
		t.Fatal(err)
	}
	old := rdpterminal.Report{Operation: op, Process: &rdplaunch.Status{PID: 123, State: "running", Window: true}}
	entered, release := make(chan struct{}, 1), make(chan struct{})
	rig.serve = func(ctx context.Context, c net.Conn, _ *rdplink.Peer) error {
		return rdplink.Serve(ctx, c, term.caps, func() string { return "online" }, func(ctx context.Context, method string, _ json.RawMessage) (json.RawMessage, error) {
			if method != "task_status" {
				return nil, rdplink.ErrDenied
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			next := op
			next.State = rdpops.Waiting
			return json.Marshal(rdpterminal.Report{Operation: next, Process: &rdplaunch.Status{PID: 123, State: "running", Window: true, Dialog: true}})
		})
	}
	sid, _ := rig.connect(t, 7)
	term.mu.Lock()
	term.jobs[key] = agentJob{session: sid, result: old}
	term.mu.Unlock()
	done := make(chan object, 1)
	go func() { done <- term.taskStatus(t.Context(), key, sid) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no refresh")
	}
	wait := func(ms int) object {
		return term.invoke(t.Context(), "task_status", rdpInput(object{"session": sid, "request_id": key, "wait_ms": ms}))
	}
	got := wait(80)
	close(release)
	if got["wait_result"] != "timeout" || got["verified"] != false {
		t.Error("old window treated as current", got)
	}
	if got := <-done; got["state"] != "waiting_user" {
		t.Fatal("missing updated dialog", got)
	}
	if got := wait(2000); got["wait_result"] != "waiting_user" {
		t.Fatal("new dialog ignored", got)
	}
}

func TestAgentProcessPermissionChange(t *testing.T) {
	rights := []string{"run_task", "list_processes", "stop_process"}
	rig := mockRDP(t, rights, rights)
	term := rig.h.terminals["lab"]
	sid, _ := rig.connect(t, 9)
	s := term.current(sid, "run_task")
	path := filepath.Join(rig.term.Dir, "policy.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var policy rdpterminal.Policy
	if err := json.Unmarshal(raw, &policy); err != nil {
		t.Fatal(err)
	}
	// Ordinary allow-list, no catalog or development mode. The owner removes
	// stop_process while a process is still running.
	key := rdpKey(t)
	if got := term.invoke(t.Context(), "run_task", rdpInput(object{"session": sid, "request_id": key, "task": "demo_bat", "count": 15})); got["success"] != true {
		t.Fatal(got)
	}
	eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), key, sid)["state"] == "running" })
	policy.Allow = []string{"run_task", "list_processes"}
	next, err := json.Marshal(policy)
	if err != nil || os.WriteFile(path, next, 0600) != nil {
		t.Fatal("policy change failed")
	}
	stop := rdpterminal.Action{ID: rdpKey(t), Stop: key}
	b, _ := json.Marshal(stop)
	if reply, err := s.link.Call(t.Context(), "stop_process", b, false); err != rdplink.ErrDenied || len(reply) != 0 || s.link.State() != "paused" {
		t.Error("old permission still active", err, s.link.State())
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.link.Call(t.Context(), "status", nil, false); err != nil || s.link.State() != "online" {
		t.Fatal("restore", err)
	}
	if got := term.taskStatus(t.Context(), key, sid); got["state"] != "running" {
		t.Fatal("unauthorized stop", got)
	}
	// Only the restored permission can stop this child.
	if _, err := s.link.Call(t.Context(), "stop_process", b, false); err != nil {
		t.Fatal(err)
	}
	if got := term.taskStatus(t.Context(), key, sid); !strings.Contains(string(rdpInput(got)), "stopped") {
		t.Fatal(got)
	}
}

func TestAgentLaunchSignals(t *testing.T) {
	p := &rdplaunch.Status{State: "running", Window: true}
	out := object{"action": "start_1c", "state": "running", "execution": rdpterminal.Report{Process: p}}
	if launchSignal(out) != "window_visible" {
		t.Fatal("window")
	}
	out["action"] = "ensure_toolkit"
	if launchSignal(out) != "" {
		t.Fatal("window mistaken for readiness")
	}
	out["toolkit"] = "ready"
	if launchSignal(out) != "toolkit_ready" {
		t.Fatal("probe")
	}
	out["state"] = "waiting_user"
	if launchSignal(out) != "waiting_user" {
		t.Fatal("dialog")
	}
	out["verified"] = false
	if launchSignal(out) != "" {
		t.Fatal("stale observation")
	}
	out["state"] = "succeeded"
	if launchSignal(out) != "finished" {
		t.Fatal("history mistaken for current readiness or timeout")
	}
	out["state"] = "unknown"
	if launchSignal(out) != "unknown" {
		t.Fatal("missing inconclusive outcome")
	}
}
