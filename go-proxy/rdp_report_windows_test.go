package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpreport"
	"toolkit-proxy/internal/rdpterminal"
)

var reportRights = []string{"run_task", "list_tasks", "run_report", "upload", "download"}

const sampleCSV = "info,1\nwarn,2\ninfo,3\ninfo,4\n"

func reportDef() rdpreport.Definition {
	id := "audit_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	return rdpreport.Definition{Descriptor: rdpreport.Descriptor{ID: id, Version: "1.0", Action: rdpreport.Action, Result: "csv", Fields: []rdpreport.Field{
		{Name: "severity", Role: "level", Type: "enum", Choices: []string{"info", "warn"}},
		{Name: "lines", Role: "limit", Type: "integer", Min: 1, Max: 5, Default: json.RawMessage("2")},
		{Name: "totals", Role: "summary", Type: "boolean", Default: json.RawMessage("true")},
	}}, Input: "Проба.csv", SHA: rdpreport.Sum([]byte(sampleCSV))}
}
func (r *rdpRig) register(t *testing.T, defs ...rdpreport.Definition) {
	t.Helper()
	var p rdpterminal.Policy
	if r.term.LoadPolicy(&p) != nil {
		t.Fatal("policy")
	}
	p.Reports = defs
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if e := os.WriteFile(filepath.Join(r.term.Dir, "policy.json"), b, 0600); e != nil {
		t.Fatal(e)
	}
}
func reportArgs(s, id string, d rdpreport.Definition, params object) object {
	return object{"session": s, "request_id": id, "task": d.ID, "version": d.Version, "parameters": params}
}
func TestReportModes(t *testing.T) {
	for _, bad := range []rdplink.Access{{Mode: "admin"}, {Mode: "development"}} {
		if _, e := bad.Caps(reportRights); e == nil {
			t.Fatal("unsafe mode")
		}
	}
	for _, item := range []struct {
		pc, terminal, want string
		run                bool
	}{
		{"observe", "development", "observe", false}, {"development", "observe", "observe", false},
		{"standard", "development", "standard", true}, {"development", "development", "development", true},
		{"", "", "standard", true},
	} {
		t.Run(item.pc+"_"+item.terminal, func(t *testing.T) {
			r := mockAccess(t, reportRights, reportRights, rdplink.Access{Mode: item.pc, Isolated: true}, rdplink.Access{Mode: item.terminal, Isolated: true})
			term := r.h.terminals["lab"]
			sid, _ := r.connect(t, 11)
			code, wire := r.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/list", "{}")
			if code != 200 || !strings.Contains(wire, "rdp_list_tasks") || strings.Contains(wire, "rdp_run_task") != item.run || strings.Contains(wire, "rdp_upload") != item.run {
				t.Fatal(wire)
			}
			if term.status()["sessions"].([]object)[0]["access_mode"] != item.want {
				t.Fatal("mode")
			}
			args := reportArgs(sid, rdpKey(t), reportDef(), object{})
			out := term.invoke(t.Context(), "run_task", rdpInput(args))
			if item.run && out["error"] != "unknown_task" || !item.run && out["success"] == true {
				t.Fatal(out)
			}
			args["access_mode"] = "development"
			if term.invoke(t.Context(), "run_task", rdpInput(args))["success"] == true {
				t.Fatal("self elevation")
			}
		})
	}
}
func TestReportCatalog(t *testing.T) {
	r := mockRDP(t, reportRights, reportRights)
	term := r.h.terminals["lab"]
	sid, disconnect := r.connect(t, 17)
	call := func(m string, args object) object { return term.invoke(t.Context(), m, rdpInput(args)) }
	tools := func() string { _, b := r.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/list", "{}"); return b }
	before := tools()
	d := reportDef() // the name does not exist at build time
	unsupported := d
	unsupported.Action = "shell"
	r.register(t, unsupported)
	if o := call("list_tasks", object{"session": sid}); o["error"] != "unsupported_action" {
		t.Fatal(o)
	}
	r.register(t, d)
	if tools() != before {
		t.Fatal("schema changed")
	}
	list := call("list_tasks", object{"session": sid})
	if list["success"] != true || !strings.Contains(string(rdpInput(list)), d.ID) || strings.Contains(string(rdpInput(list)), d.Input) {
		t.Fatal(list)
	}
	key := rdpKey(t)
	invoke := func(params object) object { return call("run_task", reportArgs(sid, key, d, params)) }
	for _, params := range []object{{}, {"severity": "warn", "totals": "false"}, {"severity": "warn", "lines": 0}, {"severity": "warn", "lines": 6}, {"severity": "fatal"}, {"severity": "info", "command": "cmd"}, {"severity": nil}, {"severity": "info", "totals": nil}} {
		if invoke(params)["success"] == true {
			t.Fatal(params)
		}
	}
	for _, mix := range []object{{"version": "2"}, {"count": 2}, {"mode": "development"}, {"parameters": false}} {
		a := reportArgs(sid, key, d, object{"severity": "info"})
		for k, v := range mix {
			a[k] = v
		}
		if call("run_task", a)["success"] == true {
			t.Fatal("mix")
		}
	}
	if _, e := r.h.ledger.Get(term.peer.PairID(), key); e != rdpops.ErrNotFound {
		t.Fatal("invalid request reserved")
	}
	if e := os.WriteFile(filepath.Join(r.folder, "in", d.Input), []byte("warn,3\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if out := invoke(object{"severity": "info"}); out["state"] != "rejected" || out["reason"] != "report_input_changed" || out["scenario"].(rdpreport.Result).Runs != 0 {
		t.Fatal(out)
	}
	if e := os.Remove(filepath.Join(r.folder, "in", d.Input)); e != nil {
		t.Fatal(e)
	}
	transfer := func(method, src, dst string) {
		id := rdpKey(t)
		o := call(method, object{"session": sid, "request_id": id, "source": src, "target": dst})
		if o["success"] != true {
			t.Fatal(o)
		}
		eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), id, sid)["state"] == "succeeded" })
	}
	if e := os.WriteFile(filepath.Join(r.folder, "send", d.Input), []byte(sampleCSV), 0600); e != nil {
		t.Fatal(e)
	}
	transfer("upload", d.Input, d.Input)
	key = rdpKey(t)
	request := reportArgs(sid, key, d, object{"severity": "info"})
	code, wire := r.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/call", fmt.Sprintf(`{"name":"rdp_run_task","arguments":%s}`, rdpInput(request)))
	if code != 200 || !strings.Contains(wire, `"state":"succeeded"`) {
		t.Fatal(code, wire)
	}
	expected := "info,1\ninfo,3\n# rows=2 complete=false\n"
	out := term.taskStatus(t.Context(), key, sid)
	scenario := out["scenario"].(rdpreport.Result)
	if scenario.SHA != rdpreport.Sum([]byte(expected)) || scenario.Complete || scenario.Rows != 2 || scenario.Runs != 1 || scenario.Steps != 3 {
		t.Fatal(out)
	}
	transfer("download", out["file"].(string), "Итог.csv")
	b, e := os.ReadFile(filepath.Join(r.folder, "receive", "Итог.csv"))
	if e != nil || string(b) != expected {
		t.Fatal("wrong result")
	}
	disconnect()
	sid, _ = r.connect(t, 18)
	if call("run_task", request)["success"] == true {
		t.Fatal("stale session")
	}
	r.register(t)
	if invoke(object{"severity": "info", "lines": 2, "totals": true})["state"] != "succeeded" {
		t.Fatal("replay after removal")
	}
	if invoke(object{"severity": "warn"})["error"] != "request_conflict" {
		t.Fatal("changed arguments")
	}
	old := d
	d.Version = "2"
	r.register(t, d)
	if invoke(object{"severity": "info"})["error"] != "request_conflict" {
		t.Fatal("changed version")
	}
	key = rdpKey(t)
	if out := invoke(object{"severity": "warn", "totals": false}); out["state"] != "succeeded" || !out["scenario"].(rdpreport.Result).Complete {
		t.Fatal(out)
	}
	d = old
	d.Input = "other.csv"
	r.register(t, d)
	if call("list_tasks", object{"session": sid})["success"] == true {
		t.Fatal("replaced version")
	}
	r.register(t, old)
	if call("list_tasks", object{"session": sid})["success"] != true {
		t.Fatal("rollback")
	}
	if tools() != before {
		t.Fatal("MCP changed")
	}
	var policy rdpterminal.Policy
	if r.term.LoadPolicy(&policy) != nil {
		t.Fatal("policy")
	}
	policy.Mode = "observe"
	raw, _ := json.Marshal(policy)
	if os.WriteFile(filepath.Join(r.term.Dir, "policy.json"), raw, 0600) != nil {
		t.Fatal("revoke")
	}
	if term.taskStatus(t.Context(), key, sid)["success"] == true {
		t.Fatal("receipt after permission change")
	}
	t.Log("MCP schema stable", rdpreport.Sum([]byte(before)), "output", scenario.SHA)
}

// Drop the authenticated reply after publication. No dispatch is allowed
// when the original request is replayed after reconnection.
func TestReportLostReply(t *testing.T) { reportReplayViews(t) }
func reportReplayViews(t *testing.T) []string {
	r := mockRDP(t, reportRights, reportRights)
	term := r.h.terminals["lab"]
	d := reportDef()
	r.register(t, d)
	if e := os.WriteFile(filepath.Join(r.folder, "in", d.Input), []byte(sampleCSV), 0600); e != nil {
		t.Fatal(e)
	}
	m := terminalFixture(t, false, false)
	m.agents.names = []string{"lab"}
	m.connectAgents(r.h)
	real := r.serve
	r.serve = func(ctx context.Context, c net.Conn, p *rdplink.Peer) error {
		return real(ctx, &loseReportReply{Conn: c}, p)
	}
	sid, stop := r.connect(t, 25)
	key := rdpKey(t)
	run := func() object {
		return term.invoke(t.Context(), "run_task", rdpInput(reportArgs(sid, key, d, object{"severity": "info"})))
	}
	if o := run(); o["state"] != "unknown" {
		t.Fatal(o)
	}
	stop()
	r.serve = real
	sid, _ = r.connect(t, 26)
	if o := run(); o["state"] != "succeeded" || o["scenario"].(rdpreport.Result).Runs != 1 {
		t.Fatal(o)
	}
	entries, e := os.ReadDir(filepath.Join(r.folder, "out"))
	if e != nil || len(entries) != 1 {
		t.Fatal("replay")
	}
	if out := term.invoke(t.Context(), "task_status", rdpInput(object{"request_id": key, "session": sid})); out["state"] != "succeeded" {
		t.Fatal(out)
	}
	before := terminalAPI(t, m, "terminals?terminal=lab&request_id="+key, 200)
	if !strings.Contains(before, `"tasks":1`) || !strings.Contains(before, `"count":3`) || !strings.Contains(before, `"report_runs":1`) || !strings.Contains(before, `"steps":3`) || !strings.Contains(before, `"complete":false`) {
		t.Fatal(before)
	}
	for _, secret := range []string{"severity", d.Input, d.ID, d.SHA, "info", r.folder, ".csv", sid, term.peer.Token} {
		if strings.Contains(before, secret) {
			t.Fatal("disclosed inputs")
		}
	}
	d.Version = "2"
	r.register(t, d)
	if now := terminalAPI(t, m, "terminals?terminal=lab&request_id="+key, 200); now != before {
		t.Fatal("history changed")
	}
	views := []string{terminalAPI(t, m, "channels?terminal=lab", 200), before}
	if err := r.pc.Revoke("lab"); err != nil {
		t.Fatal(err)
	}
	terminalAPI(t, m, "terminals?terminal=lab&request_id="+key, 404)
	if run()["success"] == true {
		t.Fatal("post-revocation read")
	}
	return views
}

func TestReportCompatibility(t *testing.T) {
	for _, pcLegacy := range []bool{false, true} {
		pc, remote := reportRights, []string{"run_task"}
		if pcLegacy {
			pc, remote = remote, pc
		}
		r := mockRDP(t, pc, remote)
		term := r.h.terminals["lab"]
		session, _ := r.connect(t, 33)
		_, b := r.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/list", "{}")
		if strings.Contains(b, "rdp_list_tasks") || strings.Contains(b, `"parameters"`) || !strings.Contains(b, "demo_bat") {
			t.Fatal("promoted old pair")
		}
		if v := term.invoke(t.Context(), "run_task", rdpInput(reportArgs(session, rdpKey(t), reportDef(), object{}))); v["success"] == true {
			t.Fatal(v)
		}
	}
}
func TestReportBuiltins(t *testing.T) {
	r := mockRDP(t, reportRights, reportRights)
	term := r.h.terminals["lab"]
	sid, _ := r.connect(t, 21)
	for _, name := range []string{"demo_bat", "demo_powershell"} {
		t.Run(name, func(t *testing.T) {
			key := rdpKey(t)
			args := object{"session": sid, "task": name, "count": 1, "request_id": key}
			_, b := r.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/call", fmt.Sprintf(`{"name":"rdp_run_task","arguments":%s}`, rdpInput(args)))
			if !strings.Contains(b, `"success":true`) {
				t.Fatal(b)
			}
			var out object
			eventuallyAgent(t, func() bool {
				out = term.taskStatus(t.Context(), key, sid)
				switch out["state"] {
				case "succeeded", "failed", "rejected":
					return true
				}
				return false
			})
			if strings.Contains(string(rdpInput(out)), "policy_denied") {
				t.Skip("host policy")
			}
			info, ok := out["execution"].(rdpterminal.Report)
			if !ok || out["state"] != "succeeded" || info.Task == nil || info.Task.Rows != 1 || info.Task.SHA256 != rdpreport.Sum([]byte("row 1\r\n")) {
				t.Fatal(out)
			}
		})
	}
}

type loseReportReply struct{ net.Conn }

func (c *loseReportReply) Write(p []byte) (int, error) {
	if strings.Contains(string(p), `"scenario":`) {
		c.Close()
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}
