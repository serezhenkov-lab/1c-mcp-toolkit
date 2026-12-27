package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Independent server_host contract. The fixture emulates only the executor,
// using real registration, lease, poll and result handlers on a disposable lane.
func TestParityServerHost(t *testing.T) {
	ref := object{"_objectRef": true, "ТипОбъекта": "Справочник.Номенклатура", "УникальныйИдентификатор": uuid.NewString()}
	cases := []struct {
		name string
		args object
	}{
		{"execute_query", object{"query": "ВЫБРАТЬ 42 КАК Ответ"}},
		{"get_metadata", object{}},
		{"get_event_log", object{"levels": []string{"Error"}}},
		{"get_object_by_link", object{"link": "e1cib/data/Справочник.Номенклатура?ref=" + strings.Repeat("a", 32)}},
		{"get_link_of_object", object{"object_description": ref}},
		{"find_references_to_object", object{"target_object_description": ref, "search_scope": []string{"catalogs"}}},
		{"get_access_rights", object{"metadata_object": "Справочник.Номенклатура"}},
		{"get_bsl_syntax_help", object{"keywords": []string{"Структура"}}},
		{"execute_code", object{"code": "Результат = 42;"}},
	}
	var names []string
	for _, tc := range cases {
		names = append(names, tc.name)
	}
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	l := newLane("qa-host")
	mux := http.NewServeMux()
	laneFor := func(*http.Request) *lane { return l }
	mountHost(mux, laneFor, nil)
	mountHTTPForms(mux, laneFor, nil, nil)
	lease := ""
	request := func(t *testing.T, method, path string, body object, status int) object {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		if lease != "" {
			req.Header.Set("X-MCP-Host-Lease", lease)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s: HTTP %d, expected %d", path, rec.Code, status)
		}
		if status == http.StatusNoContent {
			return nil
		}
		var data object
		if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	registration := object{"version": 1, "finalization_owner": "proxy", "base": "demo", "registration": "test",
		"user": "", "instance": "instance", "epoch": "1", "tools": []string{"get_screenshot"}}
	request(t, "POST", "/1c/host/register", registration, 400)
	registration["tools"] = names
	reg := request(t, "POST", "/1c/host/register", registration, 200)
	if lease, _ = reg["lease"].(string); lease == "" {
		t.Fatal("server host not registered")
	}
	server := toolServer(l, nil, defs, nil)
	handler := channelMCPHandler(func(*http.Request) *mcp.Server { return server })
	mux.Handle("/mcp", handler)
	mux.Handle("/mcp/message", handler)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	endpoint := srv.URL + "/mcp?channel=" + l.name
	schemas := map[string]object{}
	for _, protocol := range []string{"streamablehttp_client", "sse_client"} {
		t.Run(protocol, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint}
			if protocol == "sse_client" {
				tr = &mcp.SSEClientTransport{Endpoint: endpoint}
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "host-parity", Version: "1"}, nil)
			s, err := client.Connect(ctx, tr, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			// A caller may skip tools/list. Neither a client-only tool nor a
			// valid code call in client context may enter the executor queue.
			for _, bad := range []struct {
				name, reason string
				args         object
			}{
				{"get_screenshot", "tool_unavailable", object{"target": "toolkit"}},
				{"execute_code", "client_context_unavailable", object{"code": "Результат = 42;", "execution_context": "client"}},
			} {
				out := catalogCall(t, s, bad.name, bad.args)
				if out["success"] != false || out["error"] != bad.reason {
					t.Fatal(bad.name, out)
				}
				request(t, "GET", "/1c/host/poll?timeout=0", nil, 204)
			}
			list, err := s.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			tools := catalogNames(t, list.Tools, names)
			input := object{}
			for name, tool := range tools {
				if tool.InputSchema == nil {
					t.Fatalf("missing schema for %s", name)
				}
				input[name] = tool.InputSchema
			}
			code := catalogObject(t, input["execute_code"])["properties"].(object)["execution_context"].(object)
			if code["default"] != "server" || !reflect.DeepEqual(code["enum"], []any{"server"}) {
				t.Fatal("unexpected host context", code)
			}
			schemas[protocol] = input
			for _, tc := range cases {
				args := tc.args
				if tc.name == "execute_code" && protocol == "sse_client" {
					args = object{"code": tc.args["code"], "execution_context": "server"}
				}
				done := make(chan error, 1)
				var result *mcp.CallToolResult
				go func() {
					var err error
					result, err = s.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: args})
					done <- err
				}()
				job := request(t, "GET", "/1c/host/poll?timeout=2", nil, 200)
				id, _ := job["id"].(string)
				if !canonical(id) || job["tool"] != tc.name || job["lease"] != lease || job["version"] != float64(1) {
					t.Fatalf("unexpected dispatch for %s", tc.name)
				}
				if tc.name == "execute_code" && job["params"].(object)["execution_context"] != "server" {
					t.Fatal("non-server dispatch")
				}
				request(t, "GET", "/1c/host/poll?timeout=0", nil, 204)
				request(t, "POST", "/1c/result", object{"id": id, "success": true, "data": tc.name}, 200)
				if err := <-done; err != nil || result.IsError {
					t.Fatal(tc.name, err)
				}
				out := result.StructuredContent.(object)["result"].(object)
				if out["success"] != true || out["data"] != tc.name {
					t.Fatal("wrong result", tc.name)
				}
			}
			request(t, "GET", "/1c/host/poll?timeout=0", nil, 204)
		})
	}
	if t.Failed() || len(schemas) != 2 {
		return
	}
	if !reflect.DeepEqual(schemas["streamablehttp_client"], schemas["sse_client"]) {
		t.Fatal("different server_host input schemas")
	}
	if root := os.Getenv("TOOLKIT_HOST_SCHEMA_DIR"); root != "" {
		dir := filepath.Join(root, "go-host")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for name, data := range schemas {
			raw, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name+".json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
