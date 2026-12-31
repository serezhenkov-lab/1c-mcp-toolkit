package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDebugHTTPPolling(t *testing.T) {
	if http.CanonicalHeaderKey(httpDebugHeader) != httpDebugHeader {
		t.Fatal("poll capability would be invisible to the 1C header collection")
	}
	for _, protocol := range []string{"stream", "sse"} {
		t.Run(protocol, func(t *testing.T) {
			_, fixture, stops := embeddedFixture(t)
			u, err := url.Parse(fixture.client.endpoint)
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(u.Port())
			if err != nil {
				t.Fatal(err)
			}
			client := dbgsSession{client: fixture.client, debugger: uuid.NewString()}
			targets, err := client.targets(t.Context())
			if err != nil || len(targets) != 1 {
				t.Fatal(err)
			}
			target := targets[0]
			reg, hub := openUnifiedStand(t, t.TempDir())
			form := testHello()
			cfg := httpDebugConfig{DatabaseID: form.DB, Port: port, InfobaseID: target.BaseID}
			reg.cfg.DebugHTTPChannels = map[string]httpDebugConfig{form.Channel: cfg}
			reg.cfg.fileProfiles = fixture.profiles
			journalHeader := ""
			poll := func(values ...string) http.Header {
				t.Helper()
				r := httptest.NewRequest("GET", "/1c/poll?channel="+form.Channel, nil)
				r.Header.Set("X-Toolkit-Instance", form.Instance)
				r.Header.Set("X-Toolkit-Attempt", form.Attempt)
				r.Header.Set("X-Toolkit-Database", form.DB)
				if journalHeader != "" {
					r.Header.Set(debugJournalHeader, journalHeader)
				}
				for _, v := range values {
					r.Header.Add(httpDebugHeader, v)
				}
				out := httptest.NewRecorder()
				if !reg.poll(out, r, newLane(form.Channel)) {
					t.Fatal(out.Body.String())
				}
				return out.Header()
			}
			headers := poll()
			receipt := headers.Get("X-Toolkit-Lease")
			lane := reg.lanes[form.Channel]
			if headers.Get(httpDebugHeader) != "1" || receipt == "" || lane.httpDebug != nil {
				t.Fatal("first contact granted debugger access")
			}
			confirm := fmt.Sprintf("%s/%d/7", receipt, port)
			for _, bad := range [][]string{{""}, {confirm, confirm}, {confirm + "0/1"}, {receipt + "/1/7"}, {confirm + " "}, {strings.Replace(confirm, receipt, uuid.NewString(), 1)}, {confirm[:len(confirm)-1] + "0"}} {
				poll(bad...)
				if lane.httpDebug != nil {
					t.Fatal("invalid opt-in accepted")
				}
			}
			reg.cfg.DebugHTTPChannels[form.Channel] = httpDebugConfig{DatabaseID: strings.Repeat("b", 64), Port: port, InfobaseID: target.BaseID}
			if poll(confirm).Get(httpDebugHeader) != "" || lane.httpDebug != nil {
				t.Fatal("wrong database")
			}
			reg.cfg.DebugHTTPChannels[form.Channel] = cfg
			journalHeader = "1/" + receipt + "//0"
			poll(confirm)
			d := lane.httpDebug
			if d == nil {
				t.Fatal("no debugger")
			}
			poll(confirm)
			if lane.httpDebug != d {
				t.Fatal("heartbeat replaced debugger")
			}
			server := toolServer(lane, reg.j, hub.index, nil)
			host := httptest.NewServer(channelMCPHandler(func(*http.Request) *mcp.Server { return server }))
			t.Cleanup(host.Close)
			connect := func(key, post string) *mcp.ClientSession {
				t.Helper()
				endpoint := host.URL + "/mcp?channel=" + form.Channel
				hc := &http.Client{Transport: debugRouteHeaders{key: key, binding: uuid.NewString()}}
				var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc}
				if protocol == "sse" {
					hc.Transport = debugSSEHeaders{getKey: key, postKey: post}
					tr = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: hc}
				}
				session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), tr, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { session.Close() })
				return session
			}
			key := uuid.NewString()
			first, other := connect(key, ""), connect(uuid.NewString(), key)
			checkList := func(on bool) {
				t.Helper()
				list, err := other.ListTools(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				catalogRoute(t, list.Tools, hub.index, routeHTTP, on)
				lane.mutex.Lock()
				publication := lane.publicationLocked()
				lane.mutex.Unlock()
				if (publication.Mode == "http_debug") != on || len(publication.Names) != len(list.Tools) {
					t.Fatal("monitor out of sync", publication.Mode, len(publication.Names))
				}
			}
			checkList(true)
			if debugSSECall(t, first, "debug_status", object{}, true)["available"] != true {
				t.Fatal("target missing")
			}
			lane.slot <- struct{}{} // no free dispatch slot and no form worker
			debugSSECall(t, first, "debug_attach", object{}, true)
			debugSSECall(t, other, "debug_attach", object{}, false)
			debugSSECall(t, other, "debug_detach", object{}, false)
			raw, err := base64.StdEncoding.DecodeString(poll(confirm).Get(debugJournalHeader))
			var batch debugBatch
			if err != nil || json.Unmarshal(raw, &batch) != nil || len(batch.Events) != 8 ||
				batch.Events[0].Tool != "debug_status" || batch.Events[7].Outcome != "denied" ||
				batch.Events[6].ID != batch.Events[7].ID || strings.Contains(string(raw), key) {
				t.Fatal(err, batch)
			}
			journalHeader = "1/" + receipt + "/" + batch.Stream + "/8"
			if poll(confirm).Get(debugJournalHeader) != "1" {
				t.Fatal("unconfirmed journal")
			}
			start := debugSSECall(t, first, "debug_measure_start", object{"timeout_seconds": 30}, true)
			ref := object{"measurement_id": start["measurement_id"]}
			first.Close()
			debugSSECall(t, other, "debug_measure_recover", ref, false)
			debugSSECall(t, other, "debug_measure_stop", ref, false)
			next := connect(key, "")
			debugSSECall(t, next, "debug_measure_recover", ref, true)
			result := debugSSECall(t, next, "debug_measure_stop", ref, true)
			if result["total_rows"] != float64(1) || stops.Load() != 1 {
				t.Fatal(result)
			}
			debugSSECall(t, next, "debug_measure_clear", ref, true)
			debugSSECall(t, next, "debug_detach", object{}, true)
			debugSSECall(t, next, "debug_measure_results", ref, true)
			debugSSECall(t, other, "debug_measure_results", ref, false)
			debugSSECall(t, other, "debug_measure_delete", ref, false)
			debugSSECall(t, next, "debug_attach", object{}, true)
			lane.mutex.Lock()
			f := lane.registration.forms[form.Instance]
			f.seen = time.Now().Add(-2 * registrationTTL)
			lane.registration.forms[form.Instance] = f
			lane.mutex.Unlock()
			stale, err := next.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, tool := range stale.Tools {
				if strings.HasPrefix(tool.Name, "debug_") && !debugCleanupAllowed(tool.Name) {
					t.Fatal("stale catalog", tool.Name)
				}
			}
			debugSSECall(t, next, "debug_measure_start", object{}, false)
			debugSSECall(t, next, "debug_set_breakpoint", object{"object_id": uuid.NewString(), "line": 1}, false)
			debugSSECall(t, next, "debug_detach", object{}, true)
			debugSSECall(t, next, "debug_attach", object{}, false)
			poll(confirm)
			debugSSECall(t, next, "debug_attach", object{}, true)
			<-lane.slot
			form.Attempt = uuid.NewString()
			fresh := poll()
			if fresh.Get("X-Toolkit-Lease") == receipt || d.lifetime.Err() == nil {
				t.Fatal("reused stale lease")
			}
			checkList(false)
			reply, err := next.CallTool(t.Context(), &mcp.CallToolParams{Name: "debug_status", Arguments: object{}})
			if err == nil && !reply.IsError && !strings.Contains(fmt.Sprint(reply.StructuredContent), "consumer_changed") {
				t.Fatal("old session still active", reply)
			}
			poll(confirm)
			if lane.httpDebug != nil {
				t.Fatal("accepted replayed lease")
			}
			poll(strings.Replace(confirm, receipt, fresh.Get("X-Toolkit-Lease"), 1))
			if lane.httpDebug == nil || lane.httpDebug == d {
				t.Fatal("new registration missing")
			}
			form.Instance, form.Attempt = uuid.NewString(), uuid.NewString()
			poll()
			if lane.httpDebug != nil {
				t.Fatal("duplicate form did not revoke debugger")
			}
			duplicate := reg.receipt(form.Channel, form.Instance, form.Attempt)
			if reg.leave(form.Channel, form.Instance, form.Attempt, duplicate, false) != "other_forms" {
				t.Fatal("unexpected duplicate leave")
			}
			form.Instance = d.lease.instance
			for _, f := range lane.registration.forms {
				form.Attempt = f.attempt
			}
			poll(strings.Replace(confirm, receipt, fresh.Get("X-Toolkit-Lease"), 1))
			current := lane.httpDebug
			if current == nil {
				t.Fatal("missing debugger before reset")
			}
			lane.owner.Lock()
			lane.mutex.Lock()
			reset := startReset(lane, "")
			lane.mutex.Unlock()
			if reset == nil || reset() != "reset" {
				t.Fatal("failed to reset")
			}
			lane.owner.Unlock()
			if current.lifetime.Err() == nil || lane.httpDebug != nil {
				t.Fatal("reset retained a live debugger")
			}
			if lane.active != nil || lane.control != nil || len(lane.slot) != 0 {
				t.Fatal("debugger queued work in 1C")
			}
		})
	}
}
