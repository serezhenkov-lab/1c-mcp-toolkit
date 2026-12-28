package main

import (
	"strings"
	"testing"
)

func TestMonitorTerminalLive(t *testing.T) {
	terminalLifecycle(t)
}

// Capture the same sanitized HTTP snapshots for the browser checks. The
// transport is a mutually authenticated net.Pipe pair, with no 1C session.
func terminalLifecycle(t *testing.T) []string {
	t.Helper()
	r := mockRDP(t, []string{"list"}, []string{"list"})
	terminal := r.h.terminals["lab"]
	// The disabled monitor and the default empty allowlist add no observer.
	var disabled *proxyMonitor
	disabled.connectAgents(r.h)
	(&proxyMonitor{}).connectAgents(r.h)
	if r.h.observe != nil {
		t.Fatal("observer enabled by default")
	}
	if terminal.invoke(t.Context(), "status", nil)["success"] != true {
		t.Fatal("disabled monitor blocked MCP")
	}
	m := terminalFixture(t, false, false)
	m.agents.names = []string{"lab"}
	m.connectAgents(r.h)
	id, stop := r.connect(t, 1)
	status := terminal.invoke(t.Context(), "status", nil)
	page := terminalAPI(t, m, "channels", 200)
	views := []string{page}
	if !strings.Contains(page, `"state":"online"`) || !strings.Contains(page, "rdp_list_files") || strings.Contains(page, id) ||
		strings.Contains(page, terminal.peer.Token) || status["sessions"].([]object)[0]["session"] != id {
		t.Fatal("session mismatch")
	}
	r.paused.Store(true)
	session := terminal.current(id, "status")
	if session == nil {
		t.Fatal("lost agent session")
	}
	session.link.Call(t.Context(), "status", nil, false)
	page = terminalAPI(t, m, "channels", 200)
	views = append(views, page)
	if !strings.Contains(page, `"state":"paused"`) || strings.Contains(page, "rdp_list_files") {
		t.Fatal("pause mismatch", page)
	}
	stop()
	page = terminalAPI(t, m, "channels", 200)
	views = append(views, page)
	if !strings.Contains(page, `"sessions":[]`) {
		t.Fatal("disconnect")
	}
	r.paused.Store(false)
	newID, _ := r.connect(t, 2)
	page = terminalAPI(t, m, "channels", 200)
	views = append(views, page)
	if id == newID || !strings.Contains(page, `"state":"online"`) {
		t.Fatal("reconnect")
	}
	if !strings.Contains(terminalAPI(t, m, "terminals", 200), `"count":1`) {
		t.Fatal("internal messages counted")
	}
	if err := r.pc.Revoke("lab"); err != nil {
		t.Fatal(err)
	}
	terminalAPI(t, m, "terminals", 404)
	terminalAPI(t, m, "channels?terminal=lab", 404)
	if strings.Contains(terminalAPI(t, m, "log", 200), "terminal_history") {
		t.Fatal("history link after revoke")
	}
	return views
}
