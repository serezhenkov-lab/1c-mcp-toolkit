package main

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdplink"
)

// Real browser with simulated local consent. No remote Windows session is needed.
func TestSelectionBrowser(t *testing.T) {
	if rdpenv.Dev || os.Getenv("TOOLKIT_AGENT_BROWSER") != "1" {
		t.Skip("requires Playwright and an interactive Standard test profile")
	}
	run := func(t *testing.T, m *proxyMonitor, mode string) {
		t.Helper()
		m.pairOwner.approve = func(label string) bool { return len(label) == 8 }
		srv := httptest.NewUnstartedServer(m)
		m.host = srv.Listener.Addr().String()
		srv.Start()
		defer srv.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "node", "verify_monitor_selection.cjs", srv.URL, mode)
		if out, e := cmd.CombinedOutput(); e != nil {
			t.Fatal("browser", mode, e, string(out))
		}
	}
	t.Run("legacy", func(t *testing.T) {
		r := mockAccess(t, nil, nil, rdplink.Access{Mode: "observe"}, rdplink.Access{Mode: "observe"})
		m := terminalFixture(t, false, false)
		m.connectAgents(r.h)
		old := r.h.routes()["lab"]
		run(t, m, "legacy")
		if now := r.h.routes()["lab"]; now == nil || now == old || now.managed == nil || now.peer.PairID() != old.peer.PairID() {
			t.Fatal("missing or unexpected upgrade")
		}
	})
	t.Run("project", func(t *testing.T) {
		r, _, _ := confirmedRig(t)
		m := terminalFixture(t, false, false)
		m.connectAgents(r.h)
		_, stop := r.connect(t, 9)
		defer stop()
		run(t, m, "project")
	})
}
