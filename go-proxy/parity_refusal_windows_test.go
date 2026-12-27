package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestParityRefusals(t *testing.T) {
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, transport := range []string{"http", "file"} {
		for _, protocol := range []string{"streamable", "sse"} {
			t.Run(transport+"/"+protocol, func(t *testing.T) {
				checkParityRefusals(t, defs, transport == "file", protocol == "sse")
			})
		}
	}
}

func checkParityRefusals(t *testing.T, defs map[string]*definition, file, sse bool) {
	t.Helper()
	reg := testRegistry(t, t.TempDir(), nil)
	m := testHello()
	if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, file, time.Now()); why != "" {
		t.Fatal(why)
	}
	l := reg.lanes[m.Channel]
	waitParityHandoff(t, "initial executor registration", l.available.Load)
	server := toolServer(l, reg.j, defs, &channelDirectory{router: reg.router, lanes: reg.lanes})
	httpServer := httptest.NewServer(channelMCPHandler(func(*http.Request) *mcp.Server { return server }))
	defer httpServer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	url := httpServer.URL + "/mcp?channel=" + m.Channel
	var wire mcp.Transport = &mcp.StreamableClientTransport{Endpoint: url}
	if sse {
		wire = &mcp.SSEClientTransport{Endpoint: url}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "parity-refusals", Version: "1"}, nil)
	session, err := client.Connect(ctx, wire, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	via := routeHTTP
	if file {
		via = routeFile
	}
	tools := catalogRoute(t, list.Tools, defs, via, false)
	checked := map[string]bool{}
	reject := func(name string, args object, want string) {
		t.Helper()
		out := catalogCall(t, session, name, args)
		reason, _ := out["error"].(string)
		if out["success"] != false || out["operation_id"] != nil ||
			(reason != want && !(want == "invalid_params" && strings.HasPrefix(reason, "invalid_params: "))) {
			t.Fatalf("%s: expected %s, got %v", name, want, out)
		}
		checked[name] = true
	}
	// A real registration is present, but there is no consumer polling
	// HTTP or claiming files. Failure must precede admission to the lane.
	reject("execute_query", object{"query": "  "}, "invalid_params")
	reject("execute_code", object{"code": "\t"}, "invalid_params")
	reject("get_metadata", object{"sections": []string{"forms"}}, "invalid_params")
	reject("get_event_log", object{"same_second_offset": 1}, "invalid_params")
	reject("get_object_by_link", object{"link": "e1cib/data/Справочник.Товары?ref=bad"}, "invalid_params")
	reject("get_link_of_object", object{"object_description": object{
		"_objectRef": true, "ТипОбъекта": "Справочник.Товары", "УникальныйИдентификатор": "bad",
	}}, "invalid_params")
	reject("find_references_to_object", object{"target_object_description": object{
		"_objectRef": true, "ТипОбъекта": "Справочник.Товары", "УникальныйИдентификатор": uuid.NewString(),
	}, "search_scope": []string{"invalid"}}, "invalid_params")
	reject("get_access_rights", object{"metadata_object": 42}, "invalid_params")
	reject("get_bsl_syntax_help", object{"keywords": []string{"Структура"}, "match": "invalid"}, "invalid_params")
	reject("get_screenshot", object{"target": "toolkit", "form_name": "Форма"}, "invalid_params: incompatible screenshot selectors")
	reject("set_approval_mode", object{"mode": "session_allow"}, "Для разрешения на весь сеанс выберите режим в форме обработки 1С.")
	reject("execute_code_operation", object{"code": "Результат = 42;", "request_id": "blocked", "wait_timeout_ms": -1}, "invalid_params")
	reject("get_operation", object{}, "invalid_params")
	reject("get_operation_by_request_id", object{"request_id": ""}, "invalid_request_id")
	for _, name := range []string{"get_channel_status", "list_channels"} {
		reject(name, object{"channel": "another"}, "invalid_params")
	}
	if file {
		reject("request_clock_probe", object{"channel": "another"}, "invalid_params")
		reject("request_clock_probe", object{}, "no_fresh_instance")
	} else if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "request_clock_probe", Arguments: object{}}); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatal("file-only clock probe on HTTP", err)
	}
	if out := catalogCall(t, session, "get_channel_status", object{}); out["channel"] != m.Channel || out["success"] != true {
		t.Fatal("active channel was unavailable", out)
	}

	// These legacy commands take no parameters and tolerate extra keys.
	// Use the actual route fence: after a handoff the old session must
	// never be allowed to close or restart the replacement consumer.
	if why := reg.leave(m.Channel, m.Instance, m.Attempt, reg.receipt(m.Channel, m.Instance, m.Attempt), file); why != "released" {
		t.Fatal(why)
	}
	if _, why := reg.bind(m.Channel, m.DB, m.Instance, uuid.NewString(), !file, time.Now()); why != "" {
		t.Fatal(why)
	}
	next := reg.lanes[m.Channel]
	waitParityHandoff(t, "replacement executor registration", next.available.Load)
	for _, name := range []string{"close_1c_session", "restart_1c_session"} {
		if invalid := defs[name].prepare(object{"legacy": true}); invalid != nil {
			t.Fatal("legacy argument contract changed", name, invalid)
		}
		reject(name, object{}, "consumer_changed")
	}
	for name := range tools {
		if !checked[name] {
			t.Fatal("missing refusal case", name)
		}
	}
	for _, lane := range []*lane{l, next} {
		lane.mutex.Lock()
		idle := lane.queuedLocked() == 0 && len(lane.slot) == 0 && lane.active == nil && lane.control == nil && lane.clockRequest == nil
		dir := lane.directory
		lane.mutex.Unlock()
		if !idle {
			t.Fatal("a refused call reached the queue or clock worker")
		}
		if dir != "" {
			if files, err := filepath.Glob(filepath.Join(dir, "*.request.json")); err != nil || len(files) != 0 {
				t.Fatal("unexpected file delivery", files, err)
			}
		}
	}
	for _, table := range []string{"operations", "http_delivery", "http_result_ack", "file_dispatch"} {
		dispatchCount(t, reg.j, "SELECT count(*) FROM "+table, 0)
	}
	t.Logf("%d published tools rejected before delivery", len(checked))
}
