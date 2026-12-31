package main

import (
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDebugHTTPTargetIdentity(t *testing.T) {
	t.Run("stream", func(t *testing.T) { checkHTTPDebugTarget(t, false) })
	t.Run("sse", func(t *testing.T) { checkHTTPDebugTarget(t, true) })
}

func checkHTTPDebugTarget(t *testing.T, sse bool) {
	target := measureFixture().targets[0].dbgsTarget
	item := func(v dbgsTarget) string {
		return fmt.Sprintf("<item><targetID><id>%s</id><targetType>%s</targetType><seanceNo>%d</seanceNo><seanceId>%s</seanceId><infoBaseInstanceID>%s</infoBaseInstanceID></targetID></item>",
			v.ID, v.Type, v.Number, v.SessionID, v.BaseID)
	}
	var targets atomic.Value
	var attached atomic.Int32
	targets.Store("")
	dbgs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch cmd := r.URL.Query().Get("cmd"); cmd {
		case "getDbgAllTargetStates":
			if items := targets.Load().(string); items != "" {
				fmt.Fprintf(w, "<response>%s</response>", items)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "attachDetachDbgTargets":
			attached.Add(1)
		case "attachDebugUI", "detachDebugUI", "setBreakpoints":
		default:
			t.Errorf("unexpected dbgs command %q", cmd)
		}
	}))
	t.Cleanup(dbgs.Close)
	port := dbgs.Listener.Addr().(*net.TCPAddr).Port
	reg, hub := openUnifiedStand(t, t.TempDir())
	form := testHello()
	reg.cfg.DebugHTTPChannels = map[string]httpDebugConfig{
		form.Channel: {DatabaseID: form.DB, Port: port, InfobaseID: target.BaseID},
	}
	b, why := reg.bind(form.Channel, form.DB, form.Instance, form.Attempt, false, time.Now())
	if why != "" {
		t.Fatal(why)
	}
	receipt := reg.receipt(form.Channel, form.Instance, form.Attempt)
	h := http.Header{httpDebugHeader: {fmt.Sprintf("%s/%d/%d", receipt, port, target.Number)}}
	if !reg.negotiateHTTPDebug(b, form.Instance, receipt, h) {
		t.Fatal("debugger negotiation failed")
	}
	server := toolServer(reg.lanes[form.Channel], reg.j, hub.index, nil)
	host := httptest.NewServer(channelMCPHandler(func(*http.Request) *mcp.Server { return server }))
	t.Cleanup(host.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "target", Version: "1"}, nil)
	endpoint := host.URL + "/mcp?channel=" + form.Channel
	var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint}
	if sse {
		tr = &mcp.SSEClientTransport{Endpoint: endpoint}
	}
	s, err := client.Connect(t.Context(), tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	reject := func(items, reason string) {
		t.Helper()
		targets.Store(items)
		debugSSECall(t, s, "debug_attach", object{}, false)
		status := debugSSECall(t, s, "debug_status", object{}, true)
		if status["available"] != false || !strings.Contains(fmt.Sprint(status["reason"]), reason) || attached.Load() != 0 {
			t.Fatalf("expected %q before attachment, got %v, attaches=%d", reason, status, attached.Load())
		}
	}
	reject("", "HTTP 503")
	if out := catalogCall(t, s, "get_channel_status", object{}); out["channel"] != form.Channel {
		t.Fatal(out)
	}
	list, err := s.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	legacy := slices.DeleteFunc(slices.Collect(maps.Keys(hub.index)), func(name string) bool {
		return hub.index[name].Scope == "diagnostic"
	})
	want := append(legacy, strings.Fields(`get_channel_status list_channels get_operation_by_request_id
		debug_status debug_attach debug_set_breakpoint debug_wait_for_stop debug_get_call_stack
		debug_get_variables debug_continue debug_clear_breakpoint debug_detach`)...)
	catalogNames(t, list.Tools, want)

	wrongBase, wrongNumber, nextTarget, nextSession := target, target, target, target
	wrongBase.BaseID, nextTarget.ID, nextSession.SessionID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	wrongNumber.Number++
	reject(item(wrongBase), "does not match")
	reject(item(wrongNumber), "found 0")
	reject(item(target)+item(nextTarget), "found 2")

	// A successful status pins both UUIDs before the first attach.
	targets.Store(item(target))
	status := debugSSECall(t, s, "debug_status", object{}, true)
	if status["available"] != true || status["profiles_available"] != false || status["profiles_reason"] != "profile journal unavailable" {
		t.Fatal(status)
	}
	reject(item(nextTarget), "does not match")
	reject(item(nextSession), "does not match")
	targets.Store(item(target))
	debugSSECall(t, s, "debug_attach", object{}, true)
	if attached.Load() != 1 {
		t.Fatalf("expected one verified attachment, got %d", attached.Load())
	}
	debugSSECall(t, s, "debug_detach", object{}, true)
}
