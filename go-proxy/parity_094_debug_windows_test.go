package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Even a valid owner must not terminate an active measurement by sending
// an invalid debug_detach through the native adapter.
func TestParity094InvalidDetach(t *testing.T) {
	c, _, stops := embeddedFixture(t)
	c.call(t, "debug_attach", nil)
	start := c.call(t, "debug_measure_start", object{"timeout_seconds": 30})
	ref := object{"measurement_id": start["measurement_id"]}
	c.denied(t, "debug_measure_stop", object{"measurement_id": ""})
	wrong := c.send(t, "POST", "debug_detach", object{"unknown": true}, true)
	if wrong["isError"] != true || stops.Load() != 0 {
		t.Fatalf("invalid detach returned %v, dbgs stopped %d measurements", wrong, stops.Load())
	}
	if c.call(t, "debug_status", nil)["attached"] != true {
		t.Fatal("invalid detach changed the owner")
	}
	c.call(t, "debug_measure_stop", ref)
	c.call(t, "debug_measure_clear", ref)
	c.call(t, "debug_detach", nil)
	if stops.Load() != 1 {
		t.Fatalf("got %d stops, expected 1", stops.Load())
	}
}

// Use an independent list and arguments. Only the actual route handler
// is replaced by a counter. The SDK and registration middleware are real.
func parity094DebugInputs() map[string]object {
	id := uuid.NewString()
	return map[string]object{
		"debug_status": {}, "debug_attach": {"target_type": "ServerEmulation"},
		"debug_set_breakpoint": {"object_id": id, "line": 1},
		"debug_wait_for_stop":  {}, "debug_get_call_stack": {}, "debug_get_variables": {},
		"debug_continue": {}, "debug_clear_breakpoint": {}, "debug_detach": {},
		"debug_measure_start":   {"timeout_seconds": 30, "include_server": true},
		"debug_measure_stop":    {"measurement_id": id},
		"debug_measure_results": {"measurement_id": id, "limit": 1},
		"debug_measure_clear":   {"measurement_id": id},
		"debug_measure_list":    {"limit": 1},
		"debug_measure_pin":     {"measurement_id": id, "pinned": true},
		"debug_measure_delete":  {"measurement_id": id},
		"debug_measure_extend":  {"measurement_id": id, "timeout_seconds": 1},
		"debug_measure_recover": {"measurement_id": id},
		"debug_measure_compare": {"before_id": id, "after_id": uuid.NewString()},
	}
}

func TestParity094DebugInputs(t *testing.T) {
	for _, sse := range []bool{false, true} {
		for _, mode := range []string{"local", "cluster", "no-store"} {
			t.Run(fmt.Sprintf("SSE=%t/%s", sse, mode), func(t *testing.T) {
				cluster, profiles := mode == "cluster", mode != "no-store"
				var entered atomic.Int32
				reg := newToolRegistration("test")
				mountDebugTools(reg, cluster, profiles, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					entered.Add(1)
					return fileDebugResult(object{"tool": req.Params.Name}, nil)
				})
				reg.finish()
				host := httptest.NewServer(channelMCPHandler(func(*http.Request) *mcp.Server { return reg.Server }))
				defer host.Close()
				endpoint := host.URL + "/mcp?channel=parity"
				var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint}
				if sse {
					tr = &mcp.SSEClientTransport{Endpoint: endpoint}
				}
				client, err := mcp.NewClient(&mcp.Implementation{Name: "parity", Version: "1"}, nil).Connect(t.Context(), tr, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				examples := parity094DebugInputs()
				var names []string
				for name, args := range examples {
					if !profiles && strings.HasPrefix(name, "debug_measure_") {
						_, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
						if err == nil || !strings.Contains(err.Error(), "unknown tool") || entered.Load() != 0 {
							t.Fatalf("unpublished %s was reachable: %v", name, err)
						}
						continue
					}
					names = append(names, name)
				}
				list, err := client.ListTools(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				catalogNames(t, list.Tools, names)
				invalid := func(name string, args object) {
					t.Helper()
					before := entered.Load()
					reply, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
					if err != nil || !reply.IsError || entered.Load() != before {
						t.Fatalf("invalid %s reached the route: %v, %v", name, reply, err)
					}
					if len(reply.Content) != 1 || !strings.Contains(reply.Content[0].(*mcp.TextContent).Text, "invalid") {
						t.Fatalf("%s: wrong error %v", name, reply)
					}
				}
				for _, name := range names {
					args := examples[name]
					if out := debugSSECall(t, client, name, args, true); out["tool"] != name {
						t.Fatal(name, out)
					}
					bad := catalogObject(t, args)
					bad["unknown"] = true
					invalid(name, bad)
				}
				if int(entered.Load()) != len(names) {
					t.Fatal("wrong number of handler calls", entered.Load())
				}
				if profiles {
					invalid("debug_measure_extend", object{"measurement_id": uuid.NewString(), "timeout_seconds": 0})
					invalid("debug_measure_recover", object{"measurement_id": "wrong"})
					invalid("debug_measure_stop", object{"measurement_id": ""})
				}
				invalid("debug_set_breakpoint", object{"object_id": uuid.NewString(), "line": 0})
				for _, name := range []string{"debug_status", "debug_attach"} {
					args := object{"target_type": "Server"}
					if cluster {
						debugSSECall(t, client, name, args, true)
					} else {
						invalid(name, args)
					}
				}
			})
		}
	}
}

func TestParity094InvalidBeforeBind(t *testing.T) {
	native, fixture, stops := embeddedFixture(t)
	_, lane, j := localFixture(t)
	d := &fileDebugger{lane: lane}
	d.profiles = fixture.profiles
	t.Cleanup(d.close)
	connect, _ := debugSSEServer(t, d)
	client := connect(lane.name, uuid.NewString(), "")
	for name, args := range parity094DebugInputs() {
		args["unknown"] = true
		reply := native.send(t, "POST", name, args, true)
		if reply["isError"] != true || !strings.Contains(fmt.Sprint(reply["content"]), "invalid") {
			t.Fatal("native", name, reply)
		}
		debugSSECall(t, client, name, args, false)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)
	if stops.Load() != 0 || d.binding != nil || d.session != nil {
		t.Fatal("invalid call changed the debugger")
	}
}
