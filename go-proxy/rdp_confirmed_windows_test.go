package main

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"toolkit-proxy/internal/rdpfiles"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpterminal"
)

// Local profiles only. The authenticated DVC runs in memory via rdpRig.connect.
func confirmedRig(t *testing.T) (*rdpRig, rdplink.Roots, rdplink.Roots) {
	t.Helper()
	// Keep the isolated profile short enough for the exchange root even
	// when Windows gives the test process a long sandbox TEMP path.
	dir, err := os.MkdirTemp("", "cap-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("LOCALAPPDATA", dir)
	if p, e := rdplink.ProfileDir(true); e != nil || filepath.Dir(p) != dir {
		t.Fatal("profile isolation")
	}
	pc, err := rdplink.OpenProfile(true, true)
	if err != nil {
		t.Fatal(err)
	}
	agent, err := rdplink.OpenProfile(false, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.Trust("pc", base64.StdEncoding.EncodeToString(pc.DER()), rdplink.Fingerprint(pc.DER())); err != nil {
		t.Fatal(err)
	}
	right, err := agent.Peer("pc")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = rdpterminal.InstallConfirmedPolicy(agent, right); err != nil {
			t.Fatal(err)
		}
	}
	var policy rdpterminal.Policy
	if agent.LoadPolicy(&policy) != nil {
		t.Fatal("roles")
	}
	r := &rdpRig{pc: pc, term: agent, folder: dir}
	r.svc, err = rdpterminal.Open(agent, &r.paused)
	if err != nil {
		t.Fatal("terminal", err)
	}
	t.Cleanup(r.svc.Close)
	r.serve = r.svc.Serve
	r.h, err = agentsWithProfile(t.Context(), settings{RDP: true}, nil, pc)
	if err != nil {
		t.Fatal("pc", err)
	}
	t.Cleanup(r.h.close)
	if err = r.h.addPair("lab", agent.DER()); err != nil {
		t.Fatal(err)
	}
	local := r.h.routes()["lab"].options()
	if local.Access != policy.Access || local.Roots.Send == policy.Roots.Send {
		t.Fatal("role mixup")
	}
	return r, local.Roots, policy.Roots
}

func TestConfirmedAgentWorkspace(t *testing.T) {
	r, local, remote := confirmedRig(t)
	term := r.h.terminals["lab"]
	session, disconnect := r.connect(t, 51)
	code, catalog := r.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/list", "{}")
	if code != 200 || strings.Contains(catalog, "confirmed_pair") || strings.Contains(catalog, "Стенд разработки") {
		t.Fatal("public catalog")
	}
	for m, tool := range agentTools {
		if strings.Contains(catalog, tool.name) == rdplink.FormMethod(m) {
			t.Fatal("unexpected tool visibility", m)
		}
	}
	call := func(m string, args object) object {
		args["session"] = session
		return term.invoke(t.Context(), m, rdpInput(args))
	}
	if call("workspace_status", object{})["success"] != true || call("find_files", object{"folder": "../"})["success"] == true {
		t.Fatal("workspace guard")
	}
	data := []byte("<test>" + strings.Repeat("123", 60000) + "</test>")
	if err := os.WriteFile(filepath.Join(local.Send, "sample.xml"), data, 0600); err != nil {
		t.Fatal(err)
	}
	finish := func(m string, args object) {
		t.Helper()
		key := rdpKey(t)
		args["request_id"] = key
		if o := call(m, args); o["success"] != true {
			t.Fatal(m, o)
		}
		eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), key, session)["state"] == "succeeded" })
	}
	finish("upload", object{"source": "sample.xml", "target": "check.xml"})
	tree := call("find_files", object{})
	rows, ok := tree["data"].(rdpfiles.Matches)
	if !ok || len(rows.Files) != 1 || rows.Files[0].SHA != rdplink.Fingerprint(data) {
		t.Fatal("lookup", tree)
	}
	files := []rdpfiles.Selection{rows.Files[0].Selection}
	finish("archive_files", object{"files": files, "target": "report.zip"})
	finish("copy_file", object{"files": files, "target": "copy.xml"})
	finish("move_file", object{"files": files, "target": "result.xml"})
	if _, err := os.Stat(filepath.Join(remote.Receive, "check.xml")); !os.IsNotExist(err) {
		t.Fatal("incomplete move")
	}
	finish("download", object{"source": "result.xml", "target": "checked.xml"})
	b, err := os.ReadFile(filepath.Join(local.Receive, "checked.xml"))
	if err != nil || !bytes.Equal(data, b) {
		t.Fatal("XML mismatch", err)
	}
	if err = os.WriteFile(filepath.Join(remote.Logs, "sample.log"), []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	if call("read", object{"source": "sample.log", "limit": 3})["success"] != true {
		t.Fatal("log read")
	}
	r.paused.Store(true)
	eventuallyAgent(t, func() bool { return term.current(session, "upload") == nil })
	if call("workspace_status", object{})["success"] == true {
		t.Fatal("pause ignored")
	}
	disconnect()
	r.paused.Store(false)
	session, _ = r.connect(t, 52)
	if call("workspace_status", object{})["success"] != true {
		t.Fatal("failed resume")
	}
	if err = os.WriteFile(filepath.Join(r.term.Dir, "policy.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if call("workspace_status", object{})["success"] == true {
		t.Fatal("stale permissions")
	}
	peer, err := r.term.Peer("pc")
	if err != nil || rdpterminal.InstallConfirmedPolicy(r.term, peer) == nil {
		t.Fatal("overwrote old rights")
	}
}

func TestConfirmedAgentReports(t *testing.T) {
	r, _, remote := confirmedRig(t)
	term := r.h.terminals["lab"]
	session, disconnect := r.connect(t, 53)
	run := func(args object) object { return term.invoke(t.Context(), "run_task", rdpInput(args)) }
	d := reportDef()
	r.register(t, d)
	request := func() object { return reportArgs(session, rdpKey(t), d, object{"severity": "info"}) }
	bad := request()
	bad["command"] = "sample"
	if run(bad)["success"] == true {
		t.Fatal("arbitrary command accepted")
	}
	input := filepath.Join(remote.Receive, d.Input)
	if err := os.WriteFile(input, []byte("warn,2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if o := run(request()); o["reason"] != "report_input_changed" {
		t.Fatal("input substitution", o)
	}
	if err := os.Remove(input); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, []byte(sampleCSV), 0600); err != nil {
		t.Fatal(err)
	}
	if o := run(request()); o["state"] != "succeeded" {
		t.Fatal("registered report", o)
	}
	stop := func(id string) object {
		return term.invoke(t.Context(), "stop_process", rdpInput(object{"session": session, "launch_id": id, "request_id": rdpKey(t)}))
	}
	if stop(rdpKey(t))["error"] != "not_owned" {
		t.Fatal("unknown launch")
	}
	key := rdpKey(t)
	if o := run(object{"session": session, "request_id": key, "task": "demo_bat", "count": 15}); o["success"] != true {
		t.Fatal(o)
	}
	eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), key, "")["state"] == "running" })
	disconnect()
	session, _ = r.connect(t, 54)
	if o := stop(key); o["success"] != true {
		t.Fatal("stop own report", o)
	}
	eventuallyAgent(t, func() bool {
		return strings.Contains(string(rdpInput(term.taskStatus(t.Context(), key, session))), "stopped")
	})
}
