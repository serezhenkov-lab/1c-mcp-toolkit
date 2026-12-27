package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/windows"
)

// The experimental /debug/mcp is separate from the main channel. No dbgs
// connection is needed to list its tools or refuse an unattached request.
func TestStandaloneDebugCatalog(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server := httptest.NewServer(newLocalDebugger(0).handler(ctx))
	defer server.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "catalog", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/debug/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	catalogNames(t, list.Tools, strings.Fields(`debug_attach debug_set_breakpoint debug_wait_for_stop
		debug_get_call_stack debug_get_variables debug_continue debug_clear_breakpoint debug_detach`))
	reply, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "debug_get_call_stack", Arguments: object{}})
	if err != nil || !reply.IsError {
		t.Fatal("unattached debug call", reply, err)
	}
}

func TestFileRotationWhileExecutorIsFinishing(t *testing.T) {
	root := t.TempDir()
	l := newLane("demo")
	channel := filepath.Join(root, l.name)
	if err := os.Mkdir(channel, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := openJournal(filepath.Join(root, "operations.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	if err := l.startSession(root, db); err != nil {
		t.Fatal(err)
	}
	old := l.directory
	id := "70b1f79b-edc2-464e-ab8d-ee8af4dcb64e"
	_, err = db.db.Exec("INSERT INTO operations (id,channel,request_key,fingerprint,tool,state,created,updated) VALUES (?,'demo','key','digest','execute_code','unknown',1,1)", id)
	if err != nil {
		t.Fatal(err)
	}
	if err := publish(filepath.Join(old, id+".running"), object{"id": id}); err != nil {
		t.Fatal(err)
	}
	if err := publish(filepath.Join(old, id+".fence.json"), object{"version": 1, "channel": l.name, "session": filepath.Base(old), "id": id}); err != nil {
		t.Fatal(err)
	}
	path, err := windows.UTF16PtrFromString(filepath.Join(channel, "executor.lock"))
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	rotateErr := l.startSession(root, db)
	closeErr := windows.CloseHandle(handle)
	if rotateErr == nil || closeErr != nil {
		t.Fatalf("rotation with busy executor: %v, unlocking: %v", rotateErr, closeErr)
	}
	pointer, err := readObject(filepath.Join(channel, "current.json"), 4096)
	if err != nil || pointer["session"] != filepath.Base(old) {
		t.Fatalf("changed active pointer while executor was busy: %v, %v", pointer, err)
	}
	if _, err := os.Stat(filepath.Join(old, "session.json")); err != nil {
		t.Fatalf("EPF lost its active session while finishing: %v", err)
	}
	if err := l.startSession(root, db); err == nil {
		t.Fatal("legacy unknown reopened")
	}
	if _, err := db.db.Exec("UPDATE operations SET state='succeeded' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if err := l.startSession(root, db); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(old, "session.json")); !os.IsNotExist(err) {
		t.Fatal("old session was not retired")
	}
	if l.directory == old {
		t.Fatal("session was not rotated")
	}
	for _, path := range []string{filepath.Join(old, "retired-current.json"), filepath.Join(old, id+".running"), filepath.Join(l.directory, "session.json")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConcurrentReservationAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operations.sqlite3")
	db, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	l := newLane("demo")
	l.available.Store(true)
	args := lookupArgs{Code: "Результат = 42;", RequestID: "repeat", ExecutionContext: "server"}
	var wg sync.WaitGroup
	ids := make(chan string, 12)
	for i := 0; i < cap(ids); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap, err := db.submit(context.Background(), l, args)
			if err != nil {
				t.Error(err)
				return
			}
			id, ok := snap["operation_id"].(string)
			if !ok {
				t.Errorf("no operation: %v", snap)
				return
			}
			ids <- id
		}()
	}
	wg.Wait()
	close(ids)
	var id string
	for got := range ids {
		if id != "" && got != id {
			t.Fatal("multiple operation IDs")
		}
		id = got
	}
	pending, err := db.snapshot(l.name, id)
	if err != nil || pending["status"] != "queued" {
		t.Fatalf("undelivered operation: %v %v", pending, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	wire, ok := l.poll(ctx, "")
	if !ok || wire["id"] != id || wire["lifecycle_version"] != 1 {
		t.Fatal("missing durable command")
	}
	if !l.finish(object{"id": id, "success": true, "lifecycle_event": "awaiting_approval", "lifecycle_seq": json.Number("1")}, "") {
		t.Fatal("approval")
	}
	snap, _ := db.snapshot(l.name, id)
	if snap["status"] != "awaiting_approval" {
		t.Fatal(snap)
	}
	if !l.finish(object{"id": id, "success": true, "data": 42}, "") {
		t.Fatal("finish")
	}
	db.close()
	db, err = openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	l.available.Store(false)
	got, err := db.submit(context.Background(), l, args)
	if err != nil || got["operation_id"] != id || got["status"] != "succeeded" {
		t.Fatalf("%v %v", got, err)
	}
	args.Code = "changed"
	got, err = db.submit(context.Background(), l, args)
	if err != nil || got["error"] != "request_conflict" {
		t.Fatal(got, err)
	}
	isolated, _ := db.snapshot("another", id)
	if isolated["error"] != "operation_not_found" {
		t.Fatal(isolated)
	}
}

func TestRetriedLifecycleEventDoesNotRewriteJournal(t *testing.T) {
	db, err := openJournal(filepath.Join(t.TempDir(), "operations.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	_, err = db.db.Exec("INSERT INTO operations (id,channel,request_key,fingerprint,tool,state,created,updated) VALUES ('op','demo','key','digest','execute_code','running',1,1)")
	if err != nil {
		t.Fatal(err)
	}
	// A redundant UPDATE fires this trigger even when clock values coincide.
	_, err = db.db.Exec("CREATE TRIGGER reject_duplicate_event BEFORE UPDATE OF event_seq ON operations WHEN OLD.event_seq=NEW.event_seq BEGIN SELECT RAISE(ABORT,'duplicate event write'); END")
	if err != nil {
		t.Fatal(err)
	}
	progress := object{"phase": "executing", "last_confirmed_step": nil, "completed_count": json.Number("0"), "elapsed_ms": json.Number("5")}
	events := []object{
		{"lifecycle_event": "awaiting_approval", "lifecycle_seq": json.Number("1")},
		{"lifecycle_event": "running", "lifecycle_seq": json.Number("2")},
		{"lifecycle_event": "progress", "lifecycle_seq": json.Number("3"), "progress": progress},
	}
	for _, event := range events {
		if !db.observe("op", event) || !db.observe("op", event) {
			t.Fatalf("event or its duplicate was rejected: %v", event["lifecycle_event"])
		}
	}
	progress["elapsed_ms"] = json.Number("6")
	if db.observe("op", events[2]) || db.observe("op", events[0]) {
		t.Fatal("accepted changed or stale event")
	}
	if err := db.finish("op", object{"success": true, "data": 42}); err != nil {
		t.Fatal(err)
	}
	if db.observe("op", events[1]) || db.finish("op", object{"success": false}) == nil || db.running("op") == nil {
		t.Fatal("accepted a transition after completion")
	}
}

func TestFencedHost(t *testing.T) {
	l := newLane("demo")
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := toolServer(l, nil, defs, nil).Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "catalog-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	listTools := func() []*mcp.Tool {
		t.Helper()
		list, err := session.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return list.Tools
	}
	mux := http.NewServeMux()
	mountHost(mux, func(*http.Request) *lane { return l }, nil)
	request := func(method, path, body, lease string) (int, object) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-MCP-Host-Lease", lease)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		var result object
		_ = json.Unmarshal(w.Body.Bytes(), &result)
		return w.Code, result
	}
	registration := `{"version":1,"finalization_owner":"proxy","base":"demo","registration":"test","user":"","instance":"i","epoch":"1","tools":["execute_query"]}`
	code, b := request("POST", "/1c/host/register", registration, "")
	if code != 200 {
		t.Fatal(code, b)
	}
	lease := b["lease"].(string)
	if tools := listTools(); len(tools) != 1 || tools[0].Name != "execute_query" {
		t.Fatal("catalog did not follow server capabilities")
	}
	code, b = request("POST", "/1c/host/register", registration, "")
	if code != 200 || b["lease"] != lease {
		t.Fatal("unstable owner")
	}
	if l.legacy() {
		t.Fatal("legacy poll took over a host")
	}
	code, _ = request("GET", "/1c/host/status", "", "stale")
	if code != 409 {
		t.Fatal(code)
	}
	code, _ = request("POST", "/1c/host/register", strings.Replace(registration, `"epoch":"1"`, `"epoch":"2"`, 1), "")
	if code != 409 {
		t.Fatal(code)
	}
	code, _ = request("POST", "/1c/host/release", "", lease)
	if code != 200 || len(listTools()) != 0 {
		t.Fatal("release")
	}
	if !l.legacy() {
		t.Fatal("catalog was not restored for the connected 1C form")
	}
	catalogRoute(t, listTools(), defs, routeHTTP, false)
}

func TestValidationBeforeDelivery(t *testing.T) {
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range strings.Fields(`set_approval_mode execute_query execute_code get_metadata get_event_log
		get_object_by_link get_link_of_object find_references_to_object get_access_rights get_bsl_syntax_help
		get_screenshot restart_1c_session close_1c_session get_operation execute_code_operation`) {
		if defs[name] == nil {
			t.Errorf("legacy command missing: %s", name)
		}
	}
	l := newLane("test")
	for name, args := range map[string]object{
		"get_metadata": {"sections": []any{"unknown"}}, "get_object_by_link": {"link": "invalid"},
		"find_references_to_object": {"target_object_description": object{}, "search_scope": []any{"documents"}},
		"get_event_log":             {"levels": []any{"invalid"}}, "get_screenshot": {"target": "toolkit", "form_name": "test"},
	} {
		out, err := defs[name].execute(context.Background(), l, nil, args)
		if err != nil || out["success"] != false {
			t.Errorf("%s: %v %v", name, out, err)
		}
	}
}

func TestRestartCanInterruptOnlyClaimedWork(t *testing.T) {
	l := newLane("test")
	ctx, done := context.WithTimeout(context.Background(), 3*time.Second)
	defer done()
	run := func(id, tool string) chan error {
		finished := make(chan error, 1)
		go func() { _, err := l.send(ctx, &job{id: id, tool: tool, done: make(chan object, 1)}); finished <- err }()
		return finished
	}
	mainDone := run("one", "get_metadata")
	first, ok := l.poll(ctx, "")
	if !ok || first["id"] != "one" {
		t.Fatal(first)
	}
	restartDone := run("two", "restart_1c_session")
	second, ok := l.poll(ctx, "")
	if !ok || second["id"] != "two" {
		t.Fatal(second)
	}
	for _, id := range []string{"one", "two"} {
		if !l.finish(object{"id": id, "success": true}, "") {
			t.Fatal(id)
		}
	}
	if <-mainDone != nil || <-restartDone != nil {
		t.Fatal("missing completion")
	}
}
func TestValidationPreservesWireNumbers(t *testing.T) {
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	a := object{"request_id": "x", "code": "Результат = 42;", "wait_timeout_ms": json.Number("500")}
	if err := defs["execute_code_operation"].compiled.Validate(schemaInstance(a)); err != nil {
		t.Fatal(err)
	}
	if a["wait_timeout_ms"] != json.Number("500") {
		t.Fatal("wire value changed")
	}
}

// A remote filesystem timestamp is not evidence that execution has stopped.
func TestClaimIgnoresFilesystemClock(t *testing.T) {
	for _, delta := range []time.Duration{-24 * time.Hour, 24 * time.Hour} {
		t.Run(delta.String(), func(t *testing.T) {
			root, l, j := localFixture(t)
			dir := l.directory
			cmd := testRead("ВЫБРАТЬ 1 КАК Ответ")
			cmd.deadline = time.Now().Add(time.Minute)
			wait := sendLocal(t, l, cmd, false)
			markClaim(t, l, cmd.id)
			stamp := time.Now().Add(delta)
			for _, suffix := range []string{".running", ".fence.json"} {
				if err := os.Chtimes(filepath.Join(dir, cmd.id+suffix), stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			if err := l.reconcile(root, j); err != nil || l.directory != dir {
				t.Fatal("premature recovery", err)
			}
			dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='published'", 1)
			respond(t, dir, cmd.id, true)
			if err := l.reconcile(root, j); err != nil {
				t.Fatal(err)
			}
			expect(t, wait, "success", true)
		})
	}
}
