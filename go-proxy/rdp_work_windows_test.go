package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"toolkit-proxy/internal/rdpfiles"
	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpterminal"
)

func TestAgentDebugPreflight(t *testing.T) {
	if os.Getenv("TOOLKIT_TEST_DBGS") != "1" {
		t.Skip("opt in to installed binaries")
	}
	const version = "8.5.1.1529"
	artifact := func(name string) rdplaunch.Artifact {
		path := filepath.Join(os.Getenv("ProgramFiles"), "1cv8", version, "bin", name)
		data, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		return rdplaunch.Artifact{Path: path, SHA256: rdplink.Fingerprint(data)}
	}
	dev := rdplink.Access{Mode: "development", Isolated: true}
	rights := []string{"check_dbgs"}
	for _, monitorOn := range []bool{false, true} {
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		defer l.Close()
		port := uint16(l.Addr().(*net.TCPAddr).Port)
		r := mockAccess(t, rights, rights, dev, dev, func(p *rdpterminal.Policy) {
			p.Launch = rdplaunch.Config{TestOnly: true, Platforms: []rdplaunch.Artifact{artifact("1cv8.exe")}, Debug: &rdplaunch.DebugRegistration{Server: artifact("dbgs.exe"), Version: version, Port: port, Client: "1cv8"}}
		})
		term := r.h.terminals["lab"]
		m := terminalFixture(t, false, false)
		if monitorOn {
			m.agents.names = []string{"lab"}
			m.connectAgents(r.h)
		}
		sid, stop := r.connect(t, 42)
		check := func(want string) {
			_, raw := r.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/call", fmt.Sprintf(`{"name":"rdp_check_dbgs","arguments":{"session":%q}}`, sid))
			if !strings.Contains(raw, `"preflight":"`+want+`"`) || strings.Contains(raw, "dbgs.exe") || strings.Contains(raw, "127.0.0.1") {
				t.Fatal("preflight", want)
			}
		}
		check("occupied")
		l.Close()
		stop()
		sid, _ = r.connect(t, 43)
		check("absent")
		if monitorOn {
			for _, q := range []string{"channels?terminal=lab", "terminals?terminal=lab"} {
				raw := terminalAPI(t, m, q, 200)
				for _, private := range []string{"dbgs.exe", version, sid, "127.0.0.1", "Program Files"} {
					if strings.Contains(raw, private) {
						t.Fatal("diagnostic leak")
					}
				}
			}
		}
	}
}

func TestAgentLogFragments(t *testing.T) {
	for _, monitorOn := range []bool{true, false} {
		r := mockRDP(t, []string{"read"}, []string{"read"})
		term := r.h.terminals["lab"]
		m := terminalFixture(t, false, false)
		if monitorOn {
			m.agents.names = []string{"lab"}
			m.connectAgents(r.h)
		}
		sid, _ := r.connect(t, 38)
		name := "local-sample.log"
		put := func(v string) {
			if err := os.WriteFile(filepath.Join(r.folder, "logs", name), []byte(v), 0600); err != nil {
				t.Fatal(err)
			}
		}
		read := func() object {
			return term.invoke(t.Context(), "read", rdpInput(object{"session": sid, "source": name, "limit": 5}))
		}
		put("Язык проверки START_OK")
		if v, ok := read()["data"].(rdpfiles.Result); !ok || !v.More || v.Text != "Яз" || v.Offset != 4 {
			t.Fatal("partial log", v)
		}
		put("START_OK password=sample-only")
		if o := read(); o["success"] == true || o["data"] != nil {
			t.Fatal("sensitive log")
		}
		if monitorOn {
			for _, q := range []string{"channels?terminal=lab", "terminals?terminal=lab"} {
				body := terminalAPI(t, m, q, 200)
				for _, s := range []string{name, "Яз", "START_OK", "sample-only", sid} {
					if strings.Contains(body, s) {
						t.Fatal("log leak")
					}
				}
			}
		}
	}
}

func TestAgentWorkspace(t *testing.T) {
	rights := []string{"check_dbgs", "workspace_status", "find_files", "copy_file", "move_file", "archive_files"}
	dev := rdplink.Access{Mode: "development", Isolated: true}
	for _, pair := range [][2]rdplink.Access{{dev, {}}, {{}, dev}, {dev, dev}} {
		r := mockAccess(t, rights, rights, pair[0], pair[1])
		term := r.h.terminals["lab"]
		m := terminalFixture(t, false, false)
		m.agents.names = []string{"lab"}
		m.connectAgents(r.h)
		sid, stop := r.connect(t, 31)
		_, wire := r.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/list", "{}")
		search := func() object { return term.invoke(t.Context(), "find_files", rdpInput(object{"session": sid})) }
		check := term.invoke(t.Context(), "check_dbgs", rdpInput(object{"session": sid}))
		space := term.invoke(t.Context(), "workspace_status", rdpInput(object{"session": sid}))
		if pair[0] != dev || pair[1] != dev {
			if strings.Contains(wire, "rdp_move_file") || check["success"] == true || space["success"] == true || search()["success"] == true {
				t.Fatal("promotion")
			}
			continue
		}
		if !strings.Contains(wire, "rdp_move_file") {
			t.Fatal("missing action")
		}
		if check["preflight"] != "not_configured" || term.invoke(t.Context(), "check_dbgs", rdpInput(object{"session": sid, "port": 8822}))["success"] == true {
			t.Fatal(check)
		}
		if v, ok := space["data"].(rdpfiles.Space); !ok || !v.Complete || v.Receive == nil || v.Send == nil {
			t.Fatal(space)
		}
		if term.invoke(t.Context(), "workspace_status", rdpInput(object{"session": sid, "target": "C:"}))["success"] == true {
			t.Fatal("arbitrary drive")
		}
		src := filepath.Join(r.folder, "in", "private.csv")
		if os.WriteFile(src, []byte("1"), 0600) != nil {
			t.Fatal("input")
		}
		out := search()
		if out["success"] != true {
			t.Fatal(out)
		}
		files := out["data"].(rdpfiles.Matches)
		if !files.Complete || len(files.Files) != 1 {
			t.Fatal(files)
		}
		key := rdpKey(t)
		move := func(target string) object {
			return term.invoke(t.Context(), "move_file", rdpInput(object{"session": sid, "request_id": key, "files": []rdpfiles.Selection{files.Files[0].Selection}, "target": target}))
		}
		if o := move("result.csv"); o["success"] != true {
			t.Fatal(o)
		}
		eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), key, sid)["state"] == "succeeded" })
		stop()
		sid, _ = r.connect(t, 32)
		if o := move("result.csv"); o["state"] != "succeeded" || !o["prepared"].(rdpfiles.Prepared).Moved {
			t.Fatal(o)
		}
		if o := move("another.csv"); o["error"] != "request_conflict" {
			t.Fatal(o)
		}
		entries, e := os.ReadDir(filepath.Join(r.folder, "out"))
		if e != nil || len(entries) != 1 {
			t.Fatal("replay")
		}
		if _, e = os.Stat(src); !os.IsNotExist(e) {
			t.Fatal("move not confirmed")
		}
		for _, q := range []string{"channels?terminal=lab", "terminals?terminal=lab"} {
			body := terminalAPI(t, m, q, 200)
			if strings.Contains(body, "result.csv") || strings.Contains(body, files.Files[0].SHA) {
				t.Fatal("monitor leak")
			}
		}
	}
}
