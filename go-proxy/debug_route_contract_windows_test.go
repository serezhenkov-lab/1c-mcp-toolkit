package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// An MCP caller cannot turn embedded-server credentials into a target
// binding for a polling form or a DVC client.
type debugRouteHeaders struct{ token, binding, key string }

func (h debugRouteHeaders) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.Header.Set("X-Toolkit-Debug-Session", "7")
	r.Header.Set("X-Toolkit-Debug-Binding", h.binding)
	r.Header.Set(debugProfilesHeader, "1")
	r.Header.Set(profileKeyHeader, h.key)
	if h.token != "" {
		r.Header.Set("Authorization", "Bearer "+h.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestUnverifiedDebugRoutes(t *testing.T) {
	store, err := openProfiles(t.TempDir(), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.db.Close() })
	reg, hub := openUnifiedStand(t, t.TempDir())
	m := testHello()
	// A profile already exists on this channel, and a dbgs endpoint is
	// configured and listening. Neither proves the current form owns it.
	saved := measureFixture()
	now := time.Now()
	saved.meta = profileMeta{ID: saved.id, Started: now.Add(-time.Minute), Finished: &now}
	if err := store.save(m.Channel, saved); err != nil {
		t.Fatal(err)
	}
	var contacts atomic.Int32
	dbgs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacts.Add(1)
		if r.URL.Query().Get("cmd") == "getDbgAllTargetStates" {
			target := saved.targets[0]
			fmt.Fprintf(w, "<response><item><targetID><id>%s</id><targetType>%s</targetType>"+
				"<seanceNo>7</seanceNo><seanceId>%s</seanceId><infoBaseInstanceID>%s</infoBaseInstanceID>"+
				"</targetID></item></response>", target.ID, target.Type, target.SessionID, target.BaseID)
		}
	}))
	defer dbgs.Close()
	port := dbgs.Listener.Addr().(*net.TCPAddr).Port
	service := newLocalDebugger(port)
	if out := service.embeddedStatus(t.Context(), "control", 7, debugTargetOptions{}); out["available"] != true || contacts.Swap(0) == 0 {
		t.Fatal("control target is unavailable", out)
	}
	reg.cfg.debugFile, reg.cfg.debugPort, reg.cfg.fileProfiles = true, port, store
	reg.cfg.DebugFileChannels = []string{m.Channel}
	reg.cfg.fileDebugEndpoints = map[string]fileDebugEndpoint{m.Channel: {host: "127.0.0.1", port: port}}
	reg.cfg.DebugFileAliases = map[string]string{m.Channel: "DefAlias"}
	names := []string{"_debug_file_bind"}
	for _, tool := range embeddedDebugTools {
		names = append(names, tool.name)
	}
	for _, tool := range append(measureTools(), profileTools()...) {
		names = append(names, tool.Name)
	}
	if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, false, time.Now()); why != "" {
		t.Fatal(why)
	}
	l := reg.lanes[m.Channel]
	if l.debugger != nil {
		t.Fatal("polling lane inherited file debugger")
	}
	local := channelMCPHandler(func(*http.Request) *mcp.Server {
		return toolServerWithDebugger(l, reg.j, hub.index, nil, l.debugger)
	})
	host := httptest.NewServer(channelConnector{registry: reg, protected: hub, local: local})
	defer host.Close()
	check := func(route, token string) {
		t.Helper()
		for _, protocol := range []string{"stream", "sse"} {
			t.Run(route+"/"+protocol, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				defer cancel()
				endpoint := host.URL + "/mcp?channel=" + m.Channel
				hc := &http.Client{Transport: debugRouteHeaders{token, m.Binding, uuid.NewString()}}
				var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc}
				if protocol == "sse" {
					tr = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: hc}
				}
				c := mcp.NewClient(&mcp.Implementation{Name: "debug-contract", Version: "1"}, nil)
				s, err := c.Connect(ctx, tr, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if out := catalogCall(t, s, "get_channel_status", object{}); out["channel"] != m.Channel {
					t.Fatal("wrong channel")
				}
				for _, name := range names {
					args := object{}
					if name == "debug_measure_delete" || name == "debug_measure_results" || name == "debug_measure_recover" {
						args["measurement_id"] = saved.id
					}
					_, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
					var rpc *jsonrpc.Error
					if !errors.As(err, &rpc) || rpc.Code != jsonrpc.CodeInvalidParams || !strings.Contains(rpc.Message, "unknown tool") {
						t.Fatalf("%s reached a handler or failed outside MCP: %v", name, err)
					}
				}
				list, err := s.ListTools(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range list.Tools {
					if strings.HasPrefix(entry.Name, "debug_") || slices.Contains(names, entry.Name) {
						t.Fatal("unbound tool", entry.Name)
					}
				}
			})
		}
	}
	check("http", "")
	if got := reg.leave(m.Channel, m.Instance, m.Attempt, reg.receipt(m.Channel, m.Instance, m.Attempt), false); got != "released" {
		t.Fatal(got)
	}
	// Even a registered DVC peer advertising these names cannot make them
	// callable through the existing form-read capability.
	m.Attempt = uuid.NewString()
	m.Caps = append(slices.Clone(m.Caps), dvcFormReadsCap)
	m.Tools = append(append(m.Tools, dvcFormReads...), names...)
	w := localDVC(t, hub)
	gen := boundDVC(t, hub, w, m, nil)
	readyDVC(t, hub, w, gen)
	route := hub.routes[m.Channel]
	check("dvc", route.token)
	for _, name := range names {
		if out := route.invoke(t.Context(), name, object{}); out["error"] != "tool_unavailable" {
			t.Fatalf("unsupported DVC dispatch %s: %v", name, out)
		}
	}
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
	if contacts.Load() != 0 {
		t.Fatal("contacted unrelated dbgs")
	}
	if _, err := store.load(m.Channel, saved.id); err != nil {
		t.Fatal("saved profile changed", err)
	}
	dispatchCount(t, reg.j, "SELECT count(*) FROM http_delivery", 0)
	dispatchCount(t, reg.j, "SELECT count(*) FROM file_dispatch", 0)
	dispatchCount(t, hub.j, "SELECT count(*) FROM dvc_delivery", 0)
}
