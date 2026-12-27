package main

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Use the native adapter's HTTP contract and the real SQLite store. Only dbgs
// is simulated. Each successful stop emits exactly one 1C measurement packet.
type embeddedClient struct {
	server                http.Handler
	binding, session, key string
}

func (c embeddedClient) send(t *testing.T, verb, name string, args object, capable bool) object {
	t.Helper()
	if args == nil {
		args = object{}
	}
	body, err := json.Marshal(object{"method": "tools/call", "id": 1, "params": object{"name": name, "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(verb, "/internal/embedded-debug", strings.NewReader(string(body)))
	req.Header.Set("X-Toolkit-Debug-Session", "7")
	req.Header.Set("X-Toolkit-Debug-Binding", c.binding)
	req.Header.Set("Mcp-Session-Id", c.session)
	if capable {
		req.Header.Set(debugProfilesHeader, "1")
	}
	if c.key != "" {
		req.Header.Set(profileKeyHeader, c.key)
	}
	w := httptest.NewRecorder()
	c.server.ServeHTTP(w, req)
	if verb == "DELETE" && w.Code == http.StatusNoContent {
		return nil
	}
	if w.Code != 200 || c.key != "" && strings.Contains(w.Body.String(), c.key) {
		t.Fatalf("invalid %s response for %s (%d)", verb, name, w.Code)
	}
	var result object
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if verb == "GET" {
		return result
	}
	return result["result"].(object)
}

func (c embeddedClient) call(t *testing.T, name string, args object) object {
	t.Helper()
	out := c.send(t, "POST", name, args, true)
	if out["isError"] == true {
		t.Fatal(name, out["content"])
	}
	return out["structuredContent"].(object)
}

func (c embeddedClient) denied(t *testing.T, name string, args object) {
	t.Helper()
	if out := c.send(t, "POST", name, args, true); out["isError"] != true {
		t.Fatalf("%s accepted", name)
	}
}

func embeddedFixture(t *testing.T) (embeddedClient, *localDebugger, *atomic.Int32) {
	t.Helper()
	store, err := openProfiles(t.TempDir(), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.db.Close() })
	m := measureFixture()
	target := m.targets[0].dbgsTarget
	var stops atomic.Int32
	var ready atomic.Bool
	dbgs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get(profileKeyHeader) != "" {
			t.Error("credential forwarded to dbgs")
		}
		switch req.URL.Query().Get("cmd") {
		case "getDbgAllTargetStates":
			fmt.Fprintf(w, "<response><item><targetID><id>%s</id><targetType>%s</targetType><seanceNo>7</seanceNo><seanceId>%s</seanceId><infoBaseInstanceID>%s</infoBaseInstanceID></targetID></item></response>", target.ID, target.Type, target.SessionID, target.BaseID)
		case "setMeasureMode":
			var command struct {
				ID string `xml:"measureModeSeanceID"`
			}
			if err := xml.NewDecoder(req.Body).Decode(&command); err != nil {
				t.Error(err)
			}
			if command.ID == uuid.Nil.String() {
				stops.Add(1)
				ready.Store(true)
			} else {
				m.id = command.ID
			}
		case "pingDebugUIParams":
			if ready.Swap(false) {
				io.WriteString(w, "<response>"+measureEventXML(m, 0)+"</response>")
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case "attachDebugUI", "attachDetachDbgTargets", "setBreakpoints", "detachDebugUI":
		default:
			t.Error(req.URL.Query().Get("cmd"))
		}
	}))
	t.Cleanup(dbgs.Close)
	d := &localDebugger{client: dbgsClient{endpoint: dbgs.URL, http: dbgs.Client()}, profiles: store}
	t.Cleanup(d.close)
	return embeddedClient{d.embeddedHTTP(t.Context()), uuid.NewString(), uuid.NewString(), uuid.NewString()}, d, &stops
}

func TestEmbeddedProfileRecovery(t *testing.T) {
	c, d, stops := embeddedFixture(t)
	if tools := c.send(t, "GET", "", nil, false)["tools"].([]any); len(tools) != 9 {
		t.Fatal("legacy catalog")
	}
	catalog := c.send(t, "GET", "", nil, true)["tools"].([]any)
	if len(catalog) != 19 {
		t.Fatal(len(catalog))
	}
	if c.send(t, "POST", "debug_measure_list", nil, false)["isError"] != true {
		t.Fatal("unnegotiated measurement")
	}
	c.denied(t, "debug_measure_start", nil)
	c.call(t, "debug_attach", nil)
	for _, bad := range []object{{"timeout_seconds": 0}, {"timeout_seconds": 86401}, {"unknown": true}, {"scenario": nil}, {"include_server": 1}} {
		c.denied(t, "debug_measure_start", bad)
	}
	start := c.call(t, "debug_measure_start", object{"scenario": "fixture", "timeout_seconds": 30})
	id := start["measurement_id"].(string)
	ref := object{"measurement_id": id}
	if start["recoverable"] != true {
		t.Fatal("missing recovery")
	}
	c.denied(t, "debug_continue", nil)
	c.send(t, "DELETE", "", nil, true)
	next := c
	next.session = uuid.NewString()
	wrongKey, wrongBinding := next, next
	wrongKey.key = uuid.NewString()
	wrongBinding.binding = uuid.NewString()
	for _, other := range []embeddedClient{wrongKey, wrongBinding} {
		other.denied(t, "debug_measure_recover", ref)
		other.denied(t, "debug_measure_stop", ref)
		other.denied(t, "debug_measure_results", ref)
	}
	next.call(t, "debug_measure_recover", ref)
	c.denied(t, "debug_measure_stop", ref)
	c.send(t, "DELETE", "", nil, true)
	next.call(t, "debug_measure_extend", object{"measurement_id": id, "timeout_seconds": 3})
	for range 2 {
		p := next.call(t, "debug_measure_stop", ref)
		if p["partial"] != false || p["total_rows"] != float64(1) {
			t.Fatal(p)
		}
	}
	if stops.Load() != 1 {
		t.Fatal("duplicate stop")
	}
	next.call(t, "debug_measure_clear", ref)
	next.call(t, "debug_detach", nil)
	for _, other := range []embeddedClient{wrongKey, wrongBinding} {
		if len(other.call(t, "debug_measure_list", nil)["items"].([]any)) != 0 {
			t.Fatal("foreign history")
		}
		other.denied(t, "debug_measure_results", ref)
		other.denied(t, "debug_measure_delete", ref)
	}
	next.call(t, "debug_measure_pin", object{"measurement_id": id, "pinned": true})
	if len(next.call(t, "debug_measure_list", nil)["items"].([]any)) != 1 {
		t.Fatal("missing history")
	}
	if _, err := d.profiles.load("default", id); err == nil {
		t.Fatal("profile visible from file channel")
	}
	next.call(t, "debug_measure_delete", ref)
	next.denied(t, "debug_measure_results", ref)
}

func TestEmbeddedProfileDisconnect(t *testing.T) {
	for _, mode := range []string{"session-without-key", "binding-with-key"} {
		t.Run(mode, func(t *testing.T) {
			c, d, stops := embeddedFixture(t)
			c.call(t, "debug_attach", nil)
			invalid := c
			invalid.key = "short"
			invalid.denied(t, "debug_measure_start", nil)
			keyed := mode == "binding-with-key"
			if !keyed {
				c.key = ""
			}
			start := c.call(t, "debug_measure_start", object{"timeout_seconds": 30})
			if start["recoverable"] != keyed {
				t.Fatal("unexpected recovery policy")
			}
			channel := d.profileChannel
			closeRequest, next := c, c
			closeRequest.key = ""
			next.session = uuid.NewString()
			if keyed {
				closeRequest.session = ""
				next.binding = uuid.NewString()
			}
			closeRequest.send(t, "DELETE", "", nil, false)
			closeRequest.send(t, "DELETE", "", nil, false)
			if stops.Load() != 1 || d.session != nil || d.timer != nil {
				t.Fatal("disconnect must stop once and release the debugger")
			}
			id := start["measurement_id"].(string)
			saved, err := d.profiles.load(channel, id)
			if err != nil || saved.meta.Reason != "disconnect" {
				t.Fatalf("missing disconnect snapshot: %v", err)
			}
			next.denied(t, "debug_measure_results", object{"measurement_id": id})
			next.call(t, "debug_attach", nil)
			next.call(t, "debug_detach", nil)
		})
	}
}

func TestEmbeddedProfileTimeout(t *testing.T) {
	c, _, stops := embeddedFixture(t)
	c.call(t, "debug_attach", nil)
	c.call(t, "debug_measure_start", object{"timeout_seconds": 1})
	c.send(t, "DELETE", "", nil, true)
	until := time.Now().Add(7 * time.Second)
	for {
		rows := c.call(t, "debug_measure_list", nil)["items"].([]any)
		if len(rows) == 1 {
			if rows[0].(object)["reason"] != "timeout" || stops.Load() != 1 {
				t.Fatal(rows)
			}
			break
		}
		if time.Now().After(until) {
			t.Fatal("timeout did not finish measurement")
		}
		time.Sleep(40 * time.Millisecond)
	}
	c.call(t, "debug_attach", nil)
	c.call(t, "debug_detach", nil)
}

func TestEmbeddedProfileUnavailable(t *testing.T) {
	c, d, stops := embeddedFixture(t)
	c.call(t, "debug_attach", nil)
	store := d.profiles
	d.profiles = nil
	if tools := c.send(t, "GET", "", nil, true)["tools"].([]any); len(tools) != 9 {
		t.Fatal("unavailable profiles advertised")
	}
	if s := c.call(t, "debug_status", nil); s["profiles_available"] != false || s["available"] != true {
		t.Fatal(s)
	}
	c.denied(t, "debug_measure_start", nil)
	d.profiles = store
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	c.denied(t, "debug_measure_start", nil)
	if stops.Load() != 1 || d.session != nil || d.timer != nil {
		t.Fatal("failed checkpoint left an active measurement")
	}
}
