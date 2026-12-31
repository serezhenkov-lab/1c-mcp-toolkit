package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func catalogClient(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "catalog", Version: "1"}, nil)
	s, err := client.Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func catalogNames(t *testing.T, tools []*mcp.Tool, want []string) map[string]*mcp.Tool {
	t.Helper()
	found := make(map[string]*mcp.Tool, len(tools))
	for _, tool := range tools {
		if found[tool.Name] != nil {
			t.Fatalf("duplicate name %s", tool.Name)
		}
		found[tool.Name] = tool
	}
	slices.Sort(want)
	if got := slices.Sorted(maps.Keys(found)); !slices.Equal(got, want) {
		t.Fatalf("catalog mismatch: got %v, want %v", got, want)
	}
	return found
}

func catalogObject(t *testing.T, v any) object {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var obj object
	if err = json.Unmarshal(raw, &obj); err != nil || obj == nil {
		t.Fatalf("invalid object: %s", raw)
	}
	return obj
}

func catalogRoute(t *testing.T, tools []*mcp.Tool, defs map[string]*definition, via routeTransport, debug bool) map[string]*mcp.Tool {
	t.Helper()
	want := []string{"get_channel_status", "list_channels", "get_operation_by_request_id"}
	for name, d := range defs {
		if d.Scope != "diagnostic" { // No form has advertised diagnostics in these profiles.
			want = append(want, name)
		}
	}
	if via == routeDVC {
		want = strings.Fields("execute_query get_metadata execute_code_operation get_operation get_operation_by_request_id get_channel_status list_channels")
	}
	if via == routeFile {
		want = append(want, "request_clock_probe")
	}
	if debug {
		want = append(want, strings.Fields(`debug_status debug_attach debug_set_breakpoint debug_wait_for_stop debug_get_call_stack
           debug_get_variables debug_continue debug_clear_breakpoint debug_detach
           debug_measure_start debug_measure_stop debug_measure_results debug_measure_clear
           debug_measure_list debug_measure_pin debug_measure_delete debug_measure_extend debug_measure_recover debug_measure_compare`)...)
	}
	found := catalogNames(t, tools, want)
	for name, tool := range found {
		if tool.InputSchema == nil {
			t.Fatal("no input schema", name)
		}
		d := defs[name]
		if d == nil {
			continue
		}
		in := catalogObject(t, d.InputSchema)
		if via == routeDVC && name == "get_operation" {
			in["additionalProperties"] = false
			id := in["properties"].(object)["operation_id"].(object)
			id["format"] = "uuid"
			id["description"] = "Canonical nonzero operation UUID in lowercase"
		}
		if via == routeDVC && (name == "execute_query" || name == "get_metadata") {
			key := catalogObject(t, defs["execute_code_operation"].ValidationSchema.Properties["request_id"])
			if key["minLength"] != float64(1) || key["maxLength"] != float64(128) || key["type"] != "string" {
				t.Fatalf("unexpected DVC request_id constraints: %v", key)
			}
			in["properties"].(object)["request_id"] = key
		}
		if !reflect.DeepEqual(in, tool.InputSchema) || !reflect.DeepEqual(catalogObject(t, d.OutputSchema), tool.OutputSchema) {
			t.Fatalf("schema mismatch for %s (%v)", name, via)
		}
	}
	return found
}

func checkCatalogResponse(t *testing.T, tool *mcp.Tool, reply *mcp.CallToolResult) {
	t.Helper()
	raw, err := json.Marshal(tool.OutputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err = json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := resolved.Validate(reply.StructuredContent); err != nil {
		t.Fatalf("%s: %v", tool.Name, err)
	}
}

func catalogCall(t *testing.T, client *mcp.ClientSession, name string, args object) object {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	reply, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || reply.IsError {
		t.Fatalf("call %s: %v %v", name, reply, err)
	}
	return reply.StructuredContent.(object)["result"].(object)
}

func TestCatalogProfiles(t *testing.T) {
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range []struct {
		name  string
		via   routeTransport
		debug bool
	}{{"http", routeHTTP, false}, {"file-a", routeFile, true}, {"file-b", routeFile, true}, {"dynamic-file", routeFile, false}} {
		t.Run(profile.name, func(t *testing.T) {
			l := newLane(profile.name)
			l.fileChannel = profile.via == routeFile
			var debugger *fileDebugger
			if profile.debug {
				debugger = &fileDebugger{lane: l}
			}
			server := toolServerWithDebugger(l, nil, defs, nil, debugger)
			client := catalogClient(t, server)
			list, err := client.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			catalogRoute(t, list.Tools, defs, profile.via, profile.debug)
			if v := catalogCall(t, client, "get_channel_status", object{}); v["channel"] != profile.name {
				t.Fatal(v)
			}
			if v := catalogCall(t, client, "set_approval_mode", object{"mode": "session_allow"}); v["success"] != false {
				t.Fatal(v)
			}
			t.Log("published", len(list.Tools))
		})
	}
}

// Run the actual startup path, including serverFor's debugger ownership
// check. Only the form writing .join.json is simulated.
func TestCatalogStartup(t *testing.T) {
	if args := flag.Args(); len(args) > 0 && args[0] == "catalog-child" && os.Getenv("TOOLKIT_TEST_CATALOG_CHILD") == "1" {
		os.Args = append([]string{os.Args[0]}, args[1:]...)
		flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
		if err := run(); err != nil {
			t.Fatal(err)
		}
		return
	}
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"plain", "debug-file"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			debug := mode == "debug-file"
			endpoint := startCatalogProxy(t, root, debug)
			connect := func(channel string, via routeTransport, withDebug bool) (*mcp.ClientSession, map[string]*mcp.Tool) {
				t.Helper()
				client := mcp.NewClient(&mcp.Implementation{Name: "catalog-stand", Version: "1"}, nil)
				s, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint + channel}, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
				list, err := s.ListTools(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				if via == routeFile {
					if status := catalogCall(t, s, "get_channel_status", object{}); status["transport"] != "file" || status["channel"] != channel {
						t.Fatal(status)
					}
				}
				t.Logf("%s: %d names", channel, len(list.Tools))
				return s, catalogRoute(t, list.Tools, defs, via, withDebug)
			}
			_, a := connect("file-a", routeFile, debug)
			_, b := connect("file-b", routeFile, debug)
			if !reflect.DeepEqual(a, b) {
				t.Fatal("different configured file catalogs")
			}
			old, _ := connect("new-file", routeHTTP, false)

			folder := filepath.Join(root, "exchange", ".registration")
			probe, err := readObject(filepath.Join(folder, "probe.json"), 4096)
			if err != nil {
				t.Fatal(err)
			}
			id := uuid.NewString()
			join := object{"version": 1, "channel": "new-file", "database_id": strings.Repeat("1", 64), "instance": uuid.NewString(), "attempt": id, "probe": probe["id"]}
			if err := publish(filepath.Join(folder, id+".join.json"), join); err != nil {
				t.Fatal(err)
			}
			for end := time.Now().Add(6 * time.Second); ; time.Sleep(30 * time.Millisecond) {
				reply, err := readObject(filepath.Join(folder, id+".reply.json"), 4096)
				if err == nil {
					if reply["success"] != true || reply["dynamic"] != true || reply["attempt"] != id {
						t.Fatal(reply)
					}
					break
				}
				if time.Now().After(end) {
					t.Fatal(err)
				}
			}
			if stale := catalogCall(t, old, "get_metadata", object{}); stale["error"] != "consumer_changed" {
				t.Fatal("old session retained dispatch", stale)
			}
			_, dynamic := connect("new-file", routeFile, false)
			for name, tool := range dynamic {
				if !reflect.DeepEqual(a[name], tool) {
					t.Fatal("dynamic file schema mismatch", name)
				}
			}
		})
	}
}

func startCatalogProxy(t *testing.T, root string, debug bool) string {
	return startCatalogProxyConfig(t, root, debug, object{"auto_register": true, "monitor": object{"enabled": false}})
}

func startCatalogProxyConfig(t *testing.T, root string, debug bool, cfg object) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().(*net.TCPAddr)
	listener.Close()
	cfg["port"], cfg["channels"] = addr.Port, []string{"file-a", "file-b"}
	if err := publish(filepath.Join(root, "config.json"), cfg); err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestCatalogStartup$", "--", "catalog-child", "-config", "config.json",
		"-exchange", filepath.Join(root, "exchange"), "-journal-copy", filepath.Join(root, "journal", "operations.sqlite3")}
	if debug {
		args = append(args, "-debug-file")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "TOOLKIT_TEST_CATALOG_CHILD=1", "LOCALAPPDATA="+root)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); cmd.Wait() })
	scanner := bufio.NewScanner(out)
	for scanner.Scan() {
		if strings.HasSuffix(scanner.Text(), "MCP listening on "+addr.String()) {
			return "http://" + addr.String() + "/mcp?channel="
		}
		t.Log(scanner.Text())
	}
	t.Fatal("test proxy failed to start", scanner.Err())
	return ""
}

func TestCatalogOperationContract(t *testing.T) {
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	db := admissionJournal(t)
	l := newLane("status")
	if !l.legacy() {
		t.Fatal("failed to register form")
	}
	client := catalogClient(t, toolServer(l, db, defs, nil))
	list, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tools := catalogRoute(t, list.Tools, defs, routeHTTP, false)
	var input jsonschema.Schema
	if err := json.Unmarshal(defs["execute_code_operation"].InputSchema, &input); err != nil {
		t.Fatal(err)
	}
	public, err := input.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{0, 1, 128, 129} {
		for _, delay := range []int{-1, 0, 30000, 30001} {
			args := object{"code": "Результат = 1;", "request_id": strings.Repeat("я", n), "wait_timeout_ms": delay}
			want := n > 0 && n <= 128 && delay >= 0 && delay <= 30000
			if (public.Validate(args) == nil) != want || (defs["execute_code_operation"].prepare(args) == nil) != want {
				t.Fatalf("request length %d, wait %d", n, delay)
			}
		}
	}
	for _, state := range []string{"failed", "unknown"} {
		id, created, err := db.reserve(l, lookupArgs{RequestID: state, Code: "test", ExecutionContext: "server"}, "", nil)
		if err != nil || !created {
			t.Fatal(err, created)
		}
		if err := db.running(id); err != nil {
			t.Fatal(err)
		}
		if state == "unknown" {
			err = db.abandon(id, "executor_restarted")
		} else {
			err = db.finish(id, failure("test_failure"))
		}
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_operation", Arguments: object{"operation_id": id}})
		if err != nil {
			t.Fatal(err)
		}
		checkCatalogResponse(t, tools["get_operation"], res)
		result := res.StructuredContent.(object)["result"].(object)
		if result["success"] != true || result["status"] != state || result["execution_outcome"] != state || result["result_available"] != (state == "failed") {
			t.Fatal(result)
		}
	}
}

// Exercise a form-only command with a stand-in executor. The same path also
// runs against an isolated generated catalog containing an additional tool.
func TestCatalogExtension(t *testing.T) {
	name := os.Getenv("TOOLKIT_TEST_CATALOG_EXTENSION")
	if name == "" {
		t.Skip("requires the isolated AC-07 generated catalog")
	}
	testFormOnlyCommand(t, name, object{"value": "probe"}, object{}, object{"value": nil},
		object{"value": "probe", "extra": nil}, object{"value": "probe", "extra": "bad"})
}

func TestCatalogFormOnly(t *testing.T) {
	testFormOnlyCommand(t, "get_screenshot", object{"target": "toolkit"}, object{"target": "invalid"})
}

func TestCatalogDiagnosticsFollowLiveForm(t *testing.T) {
	h := testDVCHub(t)
	l := newLane("diagnostics")
	client := catalogClient(t, toolServer(l, nil, h.index, nil))
	const name = "analyze_query"
	check := func(want bool) {
		t.Helper()
		list, err := client.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		l.mutex.Lock()
		p := l.publicationLocked()
		l.mutex.Unlock()
		visible := slices.ContainsFunc(list.Tools, func(v *mcp.Tool) bool { return v.Name == name })
		if visible != want || p.contains(name) != want || !p.contains("execute_query") {
			t.Fatalf("list %t, monitor %t, want %t", visible, p.contains(name), want)
		}
	}
	check(false)
	l.mutex.Lock()
	l.httpDetails.seen = time.Now()
	l.httpReport.version = 1
	l.httpReport.capabilities = []string{"diag_" + name}
	l.mutex.Unlock()
	check(true)
	l.mutex.Lock()
	l.httpDetails.seen = time.Now().Add(-registrationTTL)
	l.mutex.Unlock()
	check(false)
	if got := catalogCall(t, client, name, object{"query": "SELECT 1"}); got["error"] != "tool_unavailable" {
		t.Fatal(got)
	}
}

func testFormOnlyCommand(t *testing.T, name string, args object, invalid ...object) {
	t.Helper()
	h := testDVCHub(t)
	if h.index[name] == nil || hostTools[name] {
		t.Fatal("expected a form-only tool", name)
	}
	l := newLane("form")
	client := catalogClient(t, toolServer(l, nil, h.index, nil))
	list, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	catalogRoute(t, list.Tools, h.index, routeHTTP, false)
	for _, bad := range invalid {
		if got := catalogCall(t, client, name, bad); got["success"] != false || !strings.Contains(got["error"].(string), "invalid_params") {
			t.Fatal(got)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	issued := make(chan object, 1)
	go func() {
		request, ok := l.poll(ctx, "")
		if !ok || !l.finish(object{"id": request["id"], "success": true, "data": "probe"}, "") {
			issued <- nil
			return
		}
		issued <- request
	}()
	if got := catalogCall(t, client, name, args); got["success"] != true || got["data"] != "probe" {
		t.Fatal(got)
	}
	req := <-issued
	if req["tool"] != name {
		t.Fatal(req)
	}
	for k, v := range args {
		if req["params"].(object)[k] != v {
			t.Fatal(req)
		}
	}

	host := newLane("host")
	if _, ok := host.register([5]string{"demo", "test", "", "i", "1"}, hostTools); !ok {
		t.Fatal("host registration")
	}
	hostClient := catalogClient(t, toolServer(host, nil, h.index, nil))
	list, err = hostClient.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	tools := catalogNames(t, list.Tools, strings.Fields(`execute_query execute_code get_metadata get_event_log get_object_by_link
        get_link_of_object find_references_to_object get_access_rights get_bsl_syntax_help`))
	mode := tools["execute_code"].InputSchema.(object)["properties"].(object)["execution_context"].(object)
	if !reflect.DeepEqual(mode["enum"], []any{"server"}) {
		t.Fatal(mode)
	}
	code := h.index["execute_code"]
	if code.ServerDescription == "" || tools["execute_code"].Description != code.ServerDescription || code.Description == code.ServerDescription {
		t.Fatal("server-only execute_code description missing or leaked into form catalog")
	}
	if got := catalogCall(t, hostClient, name, args); got["error"] != "tool_unavailable" || len(host.slot) != 0 {
		t.Fatal(got)
	}
	if got := catalogCall(t, hostClient, "get_operation", object{"operation_id": "not-issued"}); got["error"] != "tool_unavailable" {
		t.Fatal(got)
	}

	w := localDVC(t, h)
	m := testHello()
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	dvc := clientDVC(t, h, m.Channel)
	list, err = dvc.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	catalogRoute(t, list.Tools, h.index, routeDVC, false)
	reply, err := dvc.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatal("expected an unknown tool error from DVC", reply, err)
	}
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
	dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
	t.Logf("%s: form=1, invalid=0, server_host=0, DVC=0", name)
}

func TestLiveFormCatalogParity(t *testing.T) {
	for _, restricted := range []bool{false, true} {
		h := testDVCHub(t)
		m := diagnosticHello(t, h)
		m.Caps = append(m.Caps, "direct_code_v1", "close_ack", "recovery_v1")
		for _, name := range []string{"set_approval_mode", "restart_1c_session", "close_1c_session"} {
			m.Caps = append(m.Caps, name+"_v1")
			m.Tools = append(m.Tools, name)
		}
		if restricted {
			m.Caps = slices.DeleteFunc(m.Caps, func(s string) bool { return s == "diag_inspect_form" })
		}
		want := []string{"get_channel_status", "list_channels", "get_operation_by_request_id"}
		for name := range h.index {
			if !restricted || name != "inspect_form" {
				want = append(want, name)
			}
		}
		w := localDVC(t, h)
		gen := boundDVC(t, h, w, m, nil)
		readyDVC(t, h, w, gen)
		list, err := clientDVC(t, h, m.Channel).ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		tools := catalogNames(t, list.Tools, slices.Clone(want))
		checkDVCFormSchemas(t, h.routes[m.Channel], "dvc-live", tools, slices.Clone(want))
		for _, file := range []bool{false, true} {
			l := newLane("catalog")
			expected := slices.Clone(want)
			if file {
				expected = append(expected, "request_clock_probe")
				l.fileChannel = true
				session, id := uuid.NewString(), uuid.NewString()
				l.directory = filepath.Join("missing", session)
				l.presence = presenceSnapshot{session, map[string]formObservation{id: {formSignal: formSignal{Instance: id, Session: session, Version: 1, State: "idle", Capabilities: m.Caps}, seen: time.Now()}}}
			} else {
				l.httpDetails.seen = time.Now()
				l.httpReport.version = 1
				l.httpReport.capabilities = m.Caps
			}
			client := catalogClient(t, toolServer(l, nil, h.index, nil))
			other, err := client.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			byName := catalogNames(t, other.Tools, expected)
			for name, def := range h.index {
				if def.Scope == "diagnostic" && tools[name] != nil && (!reflect.DeepEqual(tools[name].InputSchema, byName[name].InputSchema) || !reflect.DeepEqual(tools[name].OutputSchema, byName[name].OutputSchema)) {
					t.Fatal("inconsistent schemas", name)
				}
			}
		}
	}
}
