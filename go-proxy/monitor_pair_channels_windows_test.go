package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"toolkit-proxy/internal/rdplink"
)

// Exercise both the relationship calculation and the response delivered to
// the owner. All connections use independent in-memory streams.
func TestMonitorPairChannels(t *testing.T) {
	h := pairTestHub(t)
	d := testDVCHub(t)
	h.dvc = d
	m := terminalFixture(t, true, false)
	m.agents.names = []string{"lab"}
	m.connectAgents(h)
	m.configured = map[string]channelInfo{
		"alpha": {Connection: "rdp_dvc"},
		"bravo": {Connection: "rdp_dvc"},
		"other": {Connection: "rdp_dvc"},
	}
	d.connectMonitor(m)
	m.pairOwner.owner = func(*http.Request) uint32 { return 17 }
	m.pairOwner.pid, m.pairOwner.key, m.pairOwner.until = 17, "test-owner", time.Now().Add(time.Minute)

	connect := func(name string) func() {
		t.Helper()
		p := pairTestTerminal(t)
		if err := h.addPair(name, p.DER()); err != nil {
			t.Fatal(err)
		}
		if err := p.Trust("pc", base64.StdEncoding.EncodeToString(h.profile.DER()), rdplink.Fingerprint(h.profile.DER())); err != nil {
			t.Fatal(err)
		}
		active := h.routes()[name]
		rig := &rdpRig{h: h, pc: h.profile, term: p}
		rig.serve = func(ctx context.Context, c net.Conn, _ *rdplink.Peer) error {
			caps := active.options().Access.Handshake(active.caps, false)
			return rdplink.Serve(ctx, c, caps, func() string { return "online" }, func(context.Context, string, json.RawMessage) (json.RawMessage, error) { return nil, rdplink.ErrDenied })
		}
		_, stop := rig.connectAs(t, 7, name)
		return stop
	}
	bind := func(name, db string, tag byte) *dvcWire {
		t.Helper()
		hello := testHello()
		hello.Channel, hello.DB = name, strings.Repeat(db, 64)
		w := taggedDVC(t, d, pluginTag{tag})
		gen := boundDVC(t, d, w, hello, nil)
		readyDVC(t, d, w, gen)
		return w
	}
	stop := connect("lab")
	term := h.routes()["lab"]
	m.observeAgent("lab", "rdp_status", "", "succeeded", 11*time.Millisecond)
	before := terminalAPI(t, m, "terminals", 200)
	var history struct {
		Calls               []terminalCall
		Count, Polls, Tasks int
	}
	if json.Unmarshal([]byte(before), &history) != nil || history.Count != 1 || history.Polls != 1 || history.Tasks != 0 || len(history.Calls) != 1 || history.Calls[0].At <= 0 || history.Calls[0].Duration != 11 {
		t.Fatal("initial terminal history")
	}
	check := func(sessions int, channels ...string) {
		t.Helper()
		if got := m.pairChannels(term); !slices.Equal(got, channels) {
			t.Fatalf("linked channels %v, want %v", got, channels)
		}
		req := httptest.NewRequest("POST", "http://"+m.host+"/ui/pair", strings.NewReader(`{"Action":"list"}`))
		req.Header.Set("Origin", "http://"+m.host)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Toolkit-Action", "pair")
		req.Header.Set("X-Toolkit-Owner", m.pairOwner.key)
		out := httptest.NewRecorder()
		m.ServeHTTP(out, req)
		var result struct {
			Terminals []struct {
				Name     string
				Sessions int
				Channels []string
			}
		}
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &result) != nil || len(result.Terminals) == 0 {
			t.Fatal("owner list", out.Code)
		}
		row := result.Terminals[0]
		if row.Name != "lab" || row.Sessions != sessions || !slices.Equal(row.Channels, channels) {
			t.Fatalf("owner list returned %+v", row)
		}
		for _, path := range []string{"channels", "channels?terminal=lab"} {
			var reader struct {
				Terminals []struct {
					Channels []string
				}
			}
			if json.Unmarshal([]byte(terminalAPI(t, m, path, 200)), &reader) != nil || len(reader.Terminals) != 1 || !slices.Equal(reader.Terminals[0].Channels, channels) {
				t.Fatal("viewer channel links", path, reader)
			}
		}
		for _, extra := range result.Terminals[1:] {
			if len(extra.Channels) != 0 {
				t.Fatal("ambiguous binding visible on other terminal")
			}
		}
		for _, body := range []string{out.Body.String(), terminalAPI(t, m, "channels", 200), terminalAPI(t, m, "channels?terminal=lab", 200)} {
			if strings.Contains(body, "hidden-db") {
				t.Fatal("hidden binding in monitor")
			}
		}
		if got := terminalAPI(t, m, "terminals", 200); got != before {
			t.Fatal("monitor changed event time or counters")
		}
		if !strings.Contains(terminalAPI(t, m, "terminals?q=hidden-db", 200), `"count":0`) {
			t.Fatal("hidden binding in search")
		}
		var stats struct{ Totals totals }
		if json.Unmarshal([]byte(terminalAPI(t, m, "stats", 200)), &stats) != nil || stats.Totals.Count != 1 {
			t.Fatal("database counters changed")
		}
	}
	check(1)
	bravo := bind("bravo", "b", 7)
	bind("alpha", "a", 7)
	check(1, "alpha", "bravo")
	bind("hidden-db", "c", 7)
	bind("other", "d", 8)
	check(1, "alpha", "bravo")
	terminalAPI(t, m, "channels?channel=hidden-db", 404)
	terminalAPI(t, m, "channels?channel=other", 200)

	// The same mstsc tag appears on two authenticated terminals. Neither
	// may claim the channels, even when only one terminal is in reader scope.
	stopSecond := connect("second")
	check(1)
	terminalAPI(t, m, "channels?channel=alpha", 200)
	terminalAPI(t, m, "channels?channel=bravo", 200)
	stopSecond()
	check(1, "alpha", "bravo")
	// The form is still connected, but the local credential was replaced.
	// A shared tag alone must not retain the link.
	route := d.routes["alpha"]
	path := filepath.Join(d.root, "mcp-"+d.proxy+"-"+route.binding+".token")
	if err := os.WriteFile(path, []byte("replaced"), 0600); err != nil {
		t.Fatal(err)
	}
	check(1, "bravo")
	if err := os.WriteFile(path, []byte(route.token), 0600); err != nil {
		t.Fatal(err)
	}
	check(1, "alpha", "bravo")
	bravo.pipe.Close()
	eventuallyAgent(t, func() bool { return slices.Equal(m.pairChannels(term), []string{"alpha"}) })
	check(1, "alpha")
	stop()
	check(0)
}
