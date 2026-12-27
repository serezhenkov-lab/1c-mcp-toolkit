package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSharedProfileSettings(t *testing.T) {
	entry := httpDebugConfig{DatabaseID: strings.Repeat("a", 64), InfobaseID: uuid.NewString(), Port: 1550, ShareFileProfiles: true}
	cfg := settings{AutoRegister: true, DebugHTTPChannels: map[string]httpDebugConfig{"qa": entry},
		DebugFileEndpoints: map[string]string{"qa": "http://127.0.0.1:1550"}}
	if cfg.validateDebugHTTPChannels() == nil {
		t.Fatal("enabled without an explicit file permission")
	}
	cfg.DebugFileChannels = []string{"qa"}
	if cfg.validateDebugHTTPChannels() != nil || cfg.validateDebugFileChannels() != nil {
		t.Fatal("dual opt-in rejected")
	}
	for _, address := range []string{"", "http://127.0.0.1:1551", "http://dbgs.local:1550", "http://127.0.0.1:1550/probe"} {
		cfg.DebugFileEndpoints["qa"] = address
		if cfg.validateDebugHTTPChannels() == nil {
			t.Fatalf("accepted %q", address)
		}
	}
}

type profileTestHeaders []string

func (keys profileTestHeaders) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	for _, key := range keys {
		r.Header.Add(profileKeyHeader, key)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func connectProfile(t *testing.T, l *lane, reg *channelRegistry, hub *dvcHub, sse bool, keys ...string) *mcp.ClientSession {
	t.Helper()
	server := toolServerWithDebugger(l, reg.j, hub.index, nil, l.debugger)
	host := httptest.NewServer(channelMCPHandler(func(*http.Request) *mcp.Server { return server }))
	t.Cleanup(host.Close)
	hc := &http.Client{Transport: profileTestHeaders(keys)}
	endpoint := host.URL + "/mcp?channel=" + l.name
	var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc}
	if sse {
		tr = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: hc}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "shared-history", Version: "1"}, nil)
	s, err := client.Connect(t.Context(), tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func confirmFileProfile(t *testing.T, file *mcp.ClientSession, l *lane, name string, available bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	attached := make(chan error, 1)
	go func() {
		res, err := file.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: object{}})
		if err == nil && res.IsError {
			err = fmt.Errorf("file %s: %v", name, res.Content[0])
		} else if err == nil && name == "debug_status" && res.StructuredContent.(object)["available"] != available {
			err = fmt.Errorf("unexpected file status: %v", res.StructuredContent)
		}
		attached <- err
	}()
	var id string
	for id == "" {
		select {
		case <-ctx.Done():
			t.Fatal("missing file bind")
		case err := <-attached:
			t.Fatal("skipped file bind", err)
		case <-time.After(5 * time.Millisecond):
			l.mutex.Lock()
			if l.active != nil && l.active.tool == "_debug_file_bind" {
				id = l.active.id
			}
			l.mutex.Unlock()
		}
	}
	waitRequest(t, l, id)
	markClaim(t, l, id)
	if err := publish(filepath.Join(l.directory, id+".response.json"), object{"id": id, "success": true, "result": object{"session_number": 7, "profile_bound": true, "infobase_alias": "DefAlias"}}); err != nil {
		t.Fatal(err)
	}
	if err := <-attached; err != nil {
		t.Fatal(err)
	}
}

// Only the form and dbgs are simulated. Exercise registration, file dispatch,
// MCP, the two distinct debugger paths and a common SQLite profile journal.
func TestSharedProfileHandoff(t *testing.T) {
	_, fixture, stops := embeddedFixture(t)
	u, err := url.Parse(fixture.client.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	probe := dbgsSession{client: fixture.client, debugger: uuid.NewString()}
	targets, err := probe.targets(t.Context())
	if err != nil || len(targets) != 1 {
		t.Fatal(err)
	}
	target := targets[0]
	reg, hub := openUnifiedStand(t, t.TempDir())
	form := testHello()
	key := uuid.NewString()
	cfg := httpDebugConfig{DatabaseID: form.DB, InfobaseID: target.BaseID, Port: port, ShareFileProfiles: true}
	reg.cfg.DebugHTTPChannels = map[string]httpDebugConfig{form.Channel: cfg}
	reg.cfg.DebugFileChannels = []string{form.Channel}
	reg.cfg.DebugFileEndpoints = map[string]string{form.Channel: fixture.client.endpoint}
	reg.cfg.fileDebugEndpoints = map[string]fileDebugEndpoint{form.Channel: {host: "127.0.0.1", port: port}}
	reg.cfg.debugFile = true
	profileDir := t.TempDir()
	var age atomic.Int64
	open := func() *profileStore {
		t.Helper()
		store, err := openProfiles(profileDir, func() time.Time { return time.Now().Add(time.Duration(age.Load())) })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.db.Close() })
		reg.cfg.fileProfiles = store
		return store
	}
	store := open()
	if reg.cfg.validateDebugHTTPChannels() != nil || reg.cfg.validateDebugFileChannels() != nil {
		t.Fatal("invalid fixture")
	}
	bind := func(file bool) *lane {
		t.Helper()
		form.Attempt = uuid.NewString()
		b, why := reg.bind(form.Channel, form.DB, form.Instance, form.Attempt, file, time.Now())
		if why != "" {
			t.Fatal(why)
		}
		if !file {
			receipt := reg.receipt(form.Channel, form.Instance, form.Attempt)
			headers := http.Header{httpDebugHeader: {fmt.Sprintf("%s/%d/7", receipt, port)}}
			if !reg.negotiateHTTPDebug(b, form.Instance, receipt, headers) {
				t.Fatal("missing http debugger")
			}
		}
		return reg.lanes[form.Channel]
	}
	leave := func(file bool) {
		t.Helper()
		if why := reg.leave(form.Channel, form.Instance, form.Attempt, reg.receipt(form.Channel, form.Instance, form.Attempt), file); why != "released" {
			t.Fatal(why)
		}
	}
	measure := func(s *mcp.ClientSession) object {
		t.Helper()
		start := debugSSECall(t, s, "debug_measure_start", object{"scenario": "same", "timeout_seconds": 30}, true)
		ref := object{"measurement_id": start["measurement_id"]}
		res := debugSSECall(t, s, "debug_measure_stop", ref, true)
		if res["total_rows"] != float64(1) {
			t.Fatal("missing rows")
		}
		debugSSECall(t, s, "debug_measure_clear", ref, true)
		debugSSECall(t, s, "debug_detach", object{}, true)
		return ref
	}
	httpLane := bind(false)
	first := connectProfile(t, httpLane, reg, hub, false, key)
	debugSSECall(t, first, "debug_attach", object{}, true)
	fromHTTP := measure(first)
	first.Close()
	leave(false)

	legacy := measureFixture()
	now := time.Now()
	legacy.meta = profileMeta{ID: legacy.id, Started: now.Add(-time.Minute), Finished: &now}
	if err := store.save(form.Channel, legacy); err != nil {
		t.Fatal(err)
	}
	l := bind(true)
	for end := time.Now().Add(5 * time.Second); l.isBlocked(); time.Sleep(time.Millisecond * 5) {
		if time.Now().After(end) {
			t.Fatal("file worker blocked")
		}
	}
	relayFileDebug(t, l.directory, fixture.client)
	file := connectProfile(t, l, reg, hub, true, key)
	debugSSECall(t, file, "debug_measure_results", fromHTTP, false)
	dispatchCount(t, reg.j, "SELECT count(*) FROM file_dispatch", 0)
	confirmFileProfile(t, file, l, "debug_attach", true)
	debugSSECall(t, file, "debug_measure_results", fromHTTP, true)
	debugSSECall(t, file, "debug_measure_pin", object{"measurement_id": fromHTTP["measurement_id"], "pinned": true}, true)
	legacyRef := object{"measurement_id": legacy.id}
	debugSSECall(t, file, "debug_measure_results", legacyRef, false)
	fromFile := measure(file)
	debugSSECall(t, file, "debug_measure_results", fromFile, true)
	for _, sse := range []bool{false, true} {
		other := connectProfile(t, l, reg, hub, sse, uuid.NewString())
		debugSSECall(t, other, "debug_measure_delete", fromHTTP, false)
		debugSSECall(t, other, "debug_measure_results", fromFile, false)
		if len(debugSSECall(t, other, "debug_measure_list", object{}, true)["items"].([]any)) != 0 {
			t.Fatal("wrong owner")
		}
		old := connectProfile(t, l, reg, hub, sse)
		debugSSECall(t, old, "debug_measure_results", legacyRef, true)
		debugSSECall(t, old, "debug_measure_results", fromFile, false)
		for _, invalid := range [][]string{{"short"}, {key, key}} {
			s := connectProfile(t, l, reg, hub, sse, invalid...)
			debugSSECall(t, s, "debug_measure_list", object{}, false)
		}
	}
	dispatchCount(t, reg.j, "SELECT count(*) FROM file_dispatch", 1)
	file.Close()
	leave(true)
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	store = open()
	next := connectProfile(t, bind(false), reg, hub, true, key)
	debugSSECall(t, next, "debug_measure_results", fromFile, true)
	debugSSECall(t, next, "debug_measure_results", legacyRef, false)
	debugSSECall(t, next, "debug_measure_compare", object{"before_id": fromHTTP["measurement_id"], "after_id": fromFile["measurement_id"]}, true)
	items := debugSSECall(t, next, "debug_measure_list", object{}, true)["items"].([]any)
	if len(items) != 2 || items[1].(object)["pinned"] != true || items[1].(object)["measurement_id"] != fromHTTP["measurement_id"] {
		t.Fatal("pin not preserved across routes")
	}
	debugSSECall(t, next, "debug_measure_delete", fromFile, true)
	debugSSECall(t, next, "debug_measure_results", fromFile, false)
	if stops.Load() != 2 {
		t.Fatal("unexpected repeat")
	}
	if _, err := store.load(form.Channel, legacy.id); err != nil {
		t.Fatal("lost original scope")
	}
	// Aging of a previously pinned profile still uses the original finish
	// time, even when it was pinned on file and unpinned on HTTP.
	age.Store(int64(profileRetention + time.Minute))
	if err := store.prune(); err != nil {
		t.Fatal(err)
	}
	debugSSECall(t, next, "debug_measure_results", fromHTTP, true)
	debugSSECall(t, next, "debug_measure_pin", object{"measurement_id": fromHTTP["measurement_id"], "pinned": false}, true)
	debugSSECall(t, next, "debug_measure_results", fromHTTP, false)
	if err := store.prune(); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := store.db.QueryRow("SELECT count(*) FROM measurements").Scan(&left); err != nil || left != 0 {
		t.Fatal("expired profiles left after cleanup", left, err)
	}
}

func TestSharedProfileProof(t *testing.T) {
	form := testHello()
	l := newLane(form.Channel)
	l.fileChannel = true
	l.registration.channelBinding = channelBinding{name: form.Channel, database: form.DB, file: true, dynamic: true}
	owners := &channelOwners{}
	lease, why := owners.reserve(l.registration.channelBinding, routeFile, form.Instance, form.Attempt)
	if why != "" || !lease.commit() {
		t.Fatal("missing lease", why)
	}
	l.registration.route = lease.stamp()
	l.registration.forms = map[string]formConnection{form.Instance: {lease: lease, attempt: form.Attempt, seen: time.Now()}}
	client := measureFixture().targets[0].dbgsTarget
	item := func(v dbgsTarget) string {
		return fmt.Sprintf("<item><targetID><id>%s</id><targetType>%s</targetType><seanceNo>%d</seanceNo><seanceId>%s</seanceId><infoBaseInstanceID>%s</infoBaseInstanceID></targetID></item>",
			v.ID, v.Type, v.Number, v.SessionID, v.BaseID)
	}
	var response atomic.Value
	var contacts atomic.Int32
	var revoke atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("cmd") {
		case "attachDebugUI", "detachDebugUI":
		case "getDbgAllTargetStates":
			contacts.Add(1)
			if revoke.Load() {
				l.mutex.Lock()
				l.epoch++
				l.mutex.Unlock()
			}
			if data := response.Load().(string); data != "" {
				fmt.Fprintf(w, "<response>%s</response>", data)
			} else {
				w.WriteHeader(503)
			}
		default:
			t.Error("history attached a target")
		}
	}))
	defer server.Close()
	d := &fileDebugger{lane: l, number: client.Number, binding: &fileDebugBinding{epoch: l.epoch, route: lease.stamp(), lease: lease},
		profileConfig: httpDebugConfig{DatabaseID: form.DB, InfobaseID: client.BaseID, Port: server.Listener.Addr().(*net.TCPAddr).Port, ShareFileProfiles: true}}
	key := sha256.Sum256([]byte(uuid.NewString()))
	scope := func(allow bool) {
		t.Helper()
		result, err := d.sharedProfileScope(t.Context(), "owner", "debug_measure_list", key)
		if allow != (err == nil) {
			t.Fatalf("expected permission %v, got %q %v", allow, result, err)
		}
		if allow {
			legacy := fmt.Sprintf("http:%x", sha256.Sum256([]byte(form.Channel+":"+form.DB+":"+client.BaseID+":"+client.ID+":"+client.SessionID+":key:"+string(key[:]))))
			if result != legacy {
				t.Fatal("old HTTP journal key changed")
			}
		}
	}
	response.Store(item(client))
	scope(false)
	d.profiles = &profileStore{}
	scope(false)
	if err := d.pinProfileTarget(client); err != nil {
		t.Fatal(err)
	}
	l.registration.database = strings.Repeat("b", 64)
	scope(false)
	l.registration.database = form.DB
	l.registration.forms["duplicate"] = formConnection{}
	scope(false)
	delete(l.registration.forms, "duplicate")
	f := l.registration.forms[form.Instance]
	f.seen = time.Now().Add(-2 * registrationTTL)
	l.registration.forms[form.Instance] = f
	scope(false)
	f.seen = time.Now()
	l.registration.forms[form.Instance] = f
	if contacts.Load() != 0 {
		t.Fatal("stale registration contacted dbgs")
	}
	scope(true)
	wrongID, wrongBase, wrongSession := client, client, client
	wrongID.ID, wrongBase.BaseID, wrongSession.SessionID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, xml := range []string{"", item(client) + item(client), item(wrongID), item(wrongBase), item(wrongSession)} {
		response.Store(xml)
		scope(false)
	}
	response.Store(item(client))
	scope(true)
	revoke.Store(true)
	scope(false)
	revoke.Store(false)
	d.binding.epoch = l.epoch
	if d.pinProfileTarget(client) != nil || d.pinProfileTarget(wrongID) == nil {
		t.Fatal("file target replacement allowed")
	}
	scope(false)
}
