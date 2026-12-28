package main

import (
	"path/filepath"
	"strings"
	"testing"

	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdplink"
)

func TestRDPEnvironmentConfig(t *testing.T) {
	dev := settings{RDP: true, RDPEnvironment: "dev", Port: 49371}
	standard := settings{RDP: true, Port: 6004}
	if dev.checkEnvironment(true, 0) != nil || standard.checkEnvironment(false, 0) != nil {
		t.Fatal("matching profile rejected")
	}
	if standard.checkEnvironment(true, 49371) == nil || dev.checkEnvironment(false, 6004) == nil || dev.checkEnvironment(true, 6004) == nil {
		t.Fatal("profile crossed")
	}
	for _, c := range []settings{{RDP: true, Port: 49371}, {RDPEnvironment: "dev", Port: 49371}, {RDPEnvironment: "dev", RDP: true, Port: 6004}} {
		if c.checkEnvironment(true, 0) == nil {
			t.Fatal("invalid dev accepted")
		}
	}
	local := t.TempDir()
	cfg, exchange, journal, e := devPaths(local, "", "", "", "")
	root := filepath.Join(local, "1C-MCP-Toolkit-Dev")
	if e != nil || cfg != filepath.Join(root, "config.json") || exchange != filepath.Join(root, "exchange") || journal != filepath.Join(root, "journal", "operations.sqlite3") {
		t.Fatal("paths", e)
	}
	for i := 0; i < 4; i++ {
		var a [4]string
		a[i] = "foreign"
		if _, _, _, e := devPaths(local, a[0], a[1], a[2], a[3]); e == nil {
			t.Fatal("override", i)
		}
	}
}

func TestRDPEnvironmentEndpoints(t *testing.T) {
	channel, pipe, suffix := "MCPDVC1", "1c-mcp-toolkit-dvc1-", ""
	if rdpenv.Dev {
		channel, pipe, suffix = "MCPDEV1", "1c-mcp-toolkit-dev1-", "-Dev"
	}
	l, e := newDVCListener()
	if e != nil || l.name != `\\.\pipe\`+pipe+l.logon || (pipeAddr{}).String() != channel {
		t.Fatal("endpoint", e)
	}
	for _, pc := range []bool{false, true} {
		dir, e := rdplink.ProfileDir(pc)
		side := "Agent"
		if pc {
			side = "PC"
		}
		if e != nil || !strings.EqualFold(filepath.Base(dir), "1C-MCP-Toolkit-RDP-"+side+suffix) {
			t.Fatal("identity", e)
		}
	}
}
