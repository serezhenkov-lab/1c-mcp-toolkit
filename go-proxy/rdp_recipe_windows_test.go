package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"toolkit-proxy/internal/rdpreport"
)

// A test-only stdin fixture for an independently authored sequence. No listener,
// no connection to a real agent, no script execution and no user-selected paths.
// Fixture controls are local to this test executable, never MCP methods.
func TestReportRecipe(t *testing.T) {
	if os.Getenv("TOOLKIT_REPORT_RECIPE") != "1" {
		t.Skip("run testdata/report_flow/verify.py")
	}
	r := mockRDP(t, reportRights, reportRights)
	term := r.h.terminals["lab"]
	if os.Getenv("TOOLKIT_REPORT_MONITOR") == "1" {
		m := terminalFixture(t, false, false)
		m.agents.names = []string{"lab"}
		m.connectAgents(r.h)
	}
	_, drop := r.connect(t, 49)
	input := bufio.NewScanner(os.Stdin)
	reply := func(v any) {
		b, e := json.Marshal(v)
		if e != nil {
			t.Fatal(e)
		}
		fmt.Println("RECIPE", string(b))
	}
	for i := 0; i < 256 && input.Scan(); i++ {
		var req struct {
			Fixture    string
			Definition rdpreport.Definition
			Name       string
			Arguments  object
		}
		if json.Unmarshal(input.Bytes(), &req) != nil {
			t.Fatal("invalid step")
		}
		switch req.Fixture {
		case "owner":
			if req.Definition.Input != "fixture.csv" || req.Definition.SHA != rdpreport.Sum([]byte(sampleCSV)) {
				t.Fatal("fixture input")
			}
			r.register(t, req.Definition)
			if os.WriteFile(filepath.Join(r.folder, "send", "fixture.csv"), []byte(sampleCSV), 0600) != nil {
				t.Fatal("input")
			}
			reply(true)
			continue
		case "reconnect":
			drop()
			_, drop = r.connect(t, 50)
			reply(true)
			continue
		case "check":
			b, e := os.ReadFile(filepath.Join(r.folder, "receive", "result.csv"))
			if e != nil {
				t.Fatal("missing result")
			}
			reply(string(b))
			return
		case "":
		default:
			t.Fatal("invalid fixture step")
		}
		method, args := "tools/call", string(input.Bytes())
		switch req.Name {
		case "":
			method, args = "tools/list", "{}"
		case "rdp_run_task":
			if req.Arguments["parameters"] == nil {
				t.Fatal("fixture does not run scripts")
			}
		case "rdp_status", "rdp_list_tasks", "rdp_upload", "rdp_download", "rdp_task_status":
		default:
			t.Fatal("unknown operation")
		}
		code, b := r.rpc("/mcp/rdp?terminal=lab", term.peer.Token, method, args)
		var response struct{ Result json.RawMessage }
		if code != 200 || json.Unmarshal([]byte(b), &response) != nil || len(response.Result) == 0 {
			t.Fatal("rpc")
		}
		reply(response.Result)
	}
	t.Fatal("recipe did not verify the returned file")
}
