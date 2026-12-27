package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// These are independent 1C wire expectations. In particular do not call
// definition.prepare() to compute what the adapter should have delivered.
type parity094Read struct {
	name                            string
	args, defaults, invalid, result object
}

func parity094Reads() []parity094Read {
	ref := object{"_objectRef": true, "ТипОбъекта": "Справочник.Номенклатура", "УникальныйИдентификатор": "7adae8e8-d149-49bb-a85c-2160b23f3062"}
	link := "e1cib/data/Справочник.Номенклатура?ref=7adae8e8d14949bba85c2160b23f3062"
	return []parity094Read{
		{"execute_query", object{"query": "ВЫБРАТЬ 42 КАК Ответ"}, object{"limit": 100, "include_schema": false, "params": object{}}, object{"query": " "},
			object{"count": 1, "data": []object{{"Ответ": 42}}, "has_more": true}},
		{"get_metadata", object{}, object{"limit": 100, "offset": 0}, object{"sections": []string{"forms"}},
			object{"data": object{"catalogs": []string{"Номенклатура"}, "truncated": true}}},
		{"get_event_log", object{"levels": []string{"Error"}}, object{"limit": 100, "same_second_offset": 0}, object{"same_second_offset": 1},
			object{"data": []object{{"level": "Error"}}, "count": 1}},
		{"get_object_by_link", object{"link": link}, nil, object{"link": "bad"}, object{"data": ref}},
		{"get_link_of_object", object{"object_description": ref}, nil, object{"object_description": object{}}, object{"data": link}},
		{"find_references_to_object", object{"target_object_description": ref, "search_scope": []string{"catalogs"}}, object{"limit_hits": 200, "limit_per_meta": 20, "timeout_budget_sec": 30}, object{"target_object_description": ref, "search_scope": []string{"invalid"}},
			object{"data": object{"coverage": "partial", "truncated": true, "hits": []object{}, "candidates_not_checked": 2}}},
		{"get_access_rights", object{"metadata_object": "Справочник.Номенклатура"}, nil, object{"metadata_object": 42},
			object{"data": object{"Read": true, "Delete": false}}},
		{"get_bsl_syntax_help", object{"keywords": []string{"Структура"}}, object{"match": "all", "limit": 100, "offset": 0, "content_page": 1}, object{"keywords": []string{}},
			object{"data": object{"keyword": "Структура", "next_page": 2}}},
		{"get_screenshot", object{"target": "toolkit"}, object{"scale_percent": 100, "show_grid": false}, object{"target": "toolkit", "form_name": "other"},
			object{"image_base64": "UE5H", "mime_type": "image/png", "window_rect": object{"x": 3}, "overlays": []object{}, "capture_complete": false, "overlay_failures": 2}},
	}
}

func (item parity094Read) checkJob(t *testing.T, id string, job object) {
	t.Helper()
	if err := item.validateJob(t, id, job); err != nil {
		t.Fatal(err)
	}
}

func (item parity094Read) validateJob(t *testing.T, id string, job object) error {
	t.Helper()
	params := catalogObject(t, item.args)
	for k, v := range item.defaults {
		params[k] = v
	}
	if job["id"] != id || job["tool"] != item.name || !reflect.DeepEqual(catalogObject(t, job["params"]), catalogObject(t, params)) {
		return fmt.Errorf("%s: wrong handler or defaults: %v, want %v", item.name, job, params)
	}
	return nil
}

// Mutate only the handlers captured by this disposable MCP server, after
// registration but before starting a session. Both public schemas are empty.
// Neither counting tools nor comparing every byte of tools/list can catch it.
func TestParity094HandlerSubstitution(t *testing.T) {
	const closeName, restartName = "close_1c_session", "restart_1c_session"
	reg := testRegistry(t, t.TempDir(), nil)
	form := testHello()
	if _, why := reg.bind(form.Channel, form.DB, form.Instance, form.Attempt, false, time.Now()); why != "" {
		t.Fatal(why)
	}
	l := reg.lanes[form.Channel]
	waitParityHandoff(t, "control registration", l.available.Load)
	var baseline []*mcp.Tool
	for _, swapped := range []bool{false, true} {
		defs, err := loadCatalog()
		if err != nil {
			t.Fatal(err)
		}
		server := toolServer(l, reg.j, defs, &channelDirectory{router: reg.router, lanes: reg.lanes})
		if swapped {
			defs[closeName].Name, defs[restartName].Name = restartName, closeName
		}
		client := catalogClient(t, server)
		list, err := client.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if !swapped {
			catalogRoute(t, list.Tools, defs, routeHTTP, false)
			baseline = list.Tools
		} else if !reflect.DeepEqual(baseline, list.Tools) {
			t.Fatal("mutation unexpectedly changed the published catalog")
		}
		for _, name := range []string{closeName, restartName} {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			done := make(chan error, 1)
			go func() {
				reply, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: object{}})
				if err == nil && reply.IsError {
					err = fmt.Errorf("unexpected MCP error %v", reply)
				}
				done <- err
			}()
			var id string
			waitParityHandoff(t, "delivery", func() bool {
				l.mutex.Lock()
				defer l.mutex.Unlock()
				if l.active == nil {
					return false
				}
				id = l.active.id
				return true
			})
			parityControlHTTP(t, receiptHandlers(reg), form, object{"success": true, "id": id}, func(job object) {
				expected := parity094Read{name: name, args: object{}}
				if mismatch := expected.validateJob(t, id, job); (mismatch != nil) != swapped {
					t.Fatalf("swapped=%t, wrong handler verdict: %v", swapped, mismatch)
				}
				if swapped {
					expected.name = map[string]string{closeName: restartName, restartName: closeName}[name]
					expected.checkJob(t, id, job)
				}
			})
			err := <-done
			cancel()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

func (item parity094Read) checkReply(t *testing.T, tool *mcp.Tool, got *mcp.CallToolResult, success bool) {
	t.Helper()
	checkCatalogResponse(t, tool, got)
	expected := catalogObject(t, item.result)
	expected["success"] = true
	if !success {
		expected = object{"success": false, "error": "private-error-" + item.name}
	} else if item.name == "get_screenshot" {
		if len(got.Content) != 3 {
			t.Fatal("missing capture metadata", got)
		}
		image, ok := got.Content[0].(*mcp.ImageContent)
		if !ok || image.MIMEType != "image/png" || string(image.Data) != "PNG" {
			t.Fatal("changed screenshot")
		}
		var rect, layers object
		if json.Unmarshal([]byte(got.Content[1].(*mcp.TextContent).Text), &rect) != nil || !reflect.DeepEqual(rect, expected["window_rect"]) ||
			json.Unmarshal([]byte(got.Content[2].(*mcp.TextContent).Text), &layers) != nil || layers["capture_complete"] != false || layers["overlay_failures"] != float64(2) || !reflect.DeepEqual(layers["overlays"], []any{}) {
			t.Fatal("incomplete screenshot metadata", rect, layers)
		}
		return
	}
	if !reflect.DeepEqual(got.StructuredContent.(object)["result"], expected) {
		t.Fatalf("%s: changed result: %v, want %v", item.name, got.StructuredContent, expected)
	}
}

func TestParity094FormReads(t *testing.T) {
	for _, route := range []string{"http", "file", "dvc"} {
		for _, protocol := range []string{"Streamable HTTP", "SSE"} {
			for _, monitor := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/monitor=%v", route, protocol, monitor), func(t *testing.T) {
					parity094Exercise(t, route, protocol, monitor)
				})
			}
		}
	}
}

func parity094Exercise(t *testing.T, route, protocol string, monitor bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	form := controlHello()
	var client *mcp.ClientSession
	var history *callHistory
	var wire *dvcWire
	var generation string
	var hub *dvcHub
	var l *lane
	var handler http.Handler
	file := route == "file"
	if route == "dvc" {
		hub = testDVCHub(t)
		if monitor {
			hub.connectMonitor(testDVCMonitor(t, false, nil))
			history = hub.monitor.history
		}
		wire = localDVC(t, hub)
		generation = boundDVC(t, hub, wire, form, nil)
		readyDVC(t, hub, wire, generation)
		client = formReadClient(t, ctx, hub.routes[form.Channel], protocol == "SSE")
	} else {
		defs, err := loadCatalog()
		if err != nil {
			t.Fatal(err)
		}
		reg := testRegistry(t, t.TempDir(), nil)
		if monitor {
			history = testHistory(t, map[string]channelInfo{})
			reg.monitor.history = history
		} else {
			reg.monitor = nil
		}
		if _, why := reg.bind(form.Channel, form.DB, form.Instance, form.Attempt, file, time.Now()); why != "" {
			t.Fatal(why)
		}
		l = reg.lanes[form.Channel]
		waitParityHandoff(t, "form registration", l.available.Load)
		server := toolServer(l, reg.j, defs, &channelDirectory{router: reg.router, lanes: reg.lanes})
		backend := httptest.NewServer(channelMCPHandler(func(*http.Request) *mcp.Server { return server }))
		defer backend.Close()
		endpoint := backend.URL + "/mcp?channel=" + form.Channel
		var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint}
		if protocol == "SSE" {
			tr = &mcp.SSEClientTransport{Endpoint: endpoint}
		}
		sdk := mcp.NewClient(&mcp.Implementation{Name: "parity", Version: "1"}, nil)
		client, err = sdk.Connect(ctx, tr, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		handler = receiptHandlers(reg)
	}
	list, err := client.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, item := range parity094Reads() {
		names = append(names, item.name)
	}
	names = append(names, strings.Fields("get_channel_status list_channels get_operation get_operation_by_request_id execute_code_operation execute_code set_approval_mode close_1c_session restart_1c_session")...)
	if file {
		names = append(names, "request_clock_probe")
	}
	tools := catalogNames(t, list.Tools, names)
	jobs := map[string]string{}
	for _, item := range parity094Reads() {
		if got := catalogCall(t, client, item.name, item.invalid); got["success"] != false || !strings.HasPrefix(fmt.Sprint(got["error"]), "invalid_params") {
			t.Fatal("invalid input reached wrong handler", item.name, got)
		}
		for _, ok := range []bool{true, false} {
			var reply *mcp.CallToolResult
			var callErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				reply, callErr = client.CallTool(ctx, &mcp.CallToolParams{Name: item.name, Arguments: item.args})
			}()
			var req object
			var id string
			if wire != nil {
				req = receiveDVC(t, wire, dRequest)
				id = req["operation_id"].(string)
				item.checkJob(t, id, req["job"].(object))
			} else {
				waitParityHandoff(t, "pending "+item.name, func() bool {
					select {
					case <-done:
						t.Fatal("premature return", item.name, reply, callErr)
					default:
					}
					l.mutex.Lock()
					defer l.mutex.Unlock()
					if l.active == nil || file && !l.active.dispatched {
						return false
					}
					id = l.active.id
					return true
				})
			}
			if !canonical(id) || jobs[id] != "" {
				t.Fatal("invalid or duplicate ID", id)
			}
			jobs[id] = item.name
			body := object{"success": ok, "id": id}
			if ok {
				for k, v := range item.result {
					body[k] = v
				}
			} else {
				body["error"] = "private-error-" + item.name
			}
			verify := func(job object) { item.checkJob(t, id, job) }
			switch route {
			case "dvc":
				directRecoveryReceipt(t, wire, generation, req, body)
				readyDVC(t, hub, wire, generation)
			case "file":
				parityControlFile(t, l, id, body, verify)
			default:
				parityControlHTTP(t, handler, form, body, verify)
			}
			<-done
			if callErr != nil || reply.IsError {
				t.Fatal(item.name, callErr, reply)
			}
			item.checkReply(t, tools[item.name], reply, ok)
		}
	}
	if len(jobs) != 18 {
		t.Fatal("wrong number of deliveries", jobs)
	}
	if file {
		dispatchCount(t, l.files, "SELECT count(*) FROM file_dispatch WHERE cleaned=1 AND ack_reaped=1", 18)
	}
	if wire != nil {
		dispatchCount(t, hub.j, "SELECT count(*) FROM dvc_delivery", 18)
		dispatchCount(t, hub.j, "SELECT count(*) FROM operations WHERE internal_read=1 AND ack_pending=0", 18)
	}
	if history != nil {
		parity094History(t, history, form.Channel, protocol, jobs)
	}
	if wire != nil {
		sendDVC(t, wire, dClose, object{"generation": generation})
		receiveDVC(t, wire, dClosed)
	}
	t.Log("9 reads, 9 executor failures, 9 invalid calls, 18 distinct deliveries")
}

func parity094History(t *testing.T, history *callHistory, channel, protocol string, jobs map[string]string) {
	t.Helper()
	q := url.Values{"channel": {channel}}
	waitParityHandoff(t, "complete command history", func() bool {
		sum := readMonitor(t, history, "stats", q)["totals"].(totals)
		return sum.Count >= 27 && sum.Active == 0
	})
	for _, daily := range []string{"0", "1"} {
		q.Set("daily", daily)
		sum := readMonitor(t, history, "stats", q)["totals"].(totals)
		if sum.Count != 27 || sum.Success != 9 || sum.Errors != 18 || history.gapTime() != nil {
			t.Fatal("wrong stats", daily, sum)
		}
	}
	for _, item := range parity094Reads() {
		q = url.Values{"channel": {channel}, "tool": {item.name}}
		records := readMonitor(t, history, "log", q)["calls"].([]callRecord)
		seen := map[string]int{}
		for _, r := range records {
			if r.Transport != protocol || r.Tool != item.name {
				t.Fatal("incorrect protocol or tool", r)
			}
			if r.Job != "" {
				if jobs[r.Job] != r.Tool || r.Outcome != r.Receipt {
					t.Fatal("handler or receipt mismatch", r)
				}
				delete(jobs, r.Job)
			} else if r.Outcome != "error" || r.Reason != "invalid_params" {
				t.Fatal("missing dispatch", r)
			}
			seen[r.Outcome+"/"+r.Reason]++
			card := readMonitor(t, history, "call", url.Values{"id": {r.ID}, "channel": {channel}})
			raw, err := json.Marshal(card)
			if err != nil || card["call"].(callRecord).Job != r.Job || strings.Contains(string(raw), "private-error-") ||
				strings.Contains(string(raw), "ВЫБРАТЬ 42") || strings.Contains(string(raw), "Номенклатура") {
				t.Fatal("unsafe or changed card", r.ID)
			}
		}
		if !reflect.DeepEqual(seen, map[string]int{"success/": 1, "error/tool_error": 1, "error/invalid_params": 1}) {
			t.Fatal(item.name, seen)
		}
	}
	if len(jobs) != 0 {
		t.Fatal("missing monitored deliveries", jobs)
	}
}
