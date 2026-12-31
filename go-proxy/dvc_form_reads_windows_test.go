package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Keep the peer's list independent of the Go allowlist and the MCP catalog.
func formReadHello() dvcHello {
	m := testHello()
	m.Caps = append(slices.Clone(m.Caps), "form_reads_v1")
	m.Tools = strings.Fields(`execute_query get_metadata execute_code get_event_log get_object_by_link
		get_link_of_object find_references_to_object get_access_rights get_bsl_syntax_help get_screenshot`)
	return m
}

func formReadClient(t *testing.T, ctx context.Context, r *dvcRoute, sse bool) *mcp.ClientSession {
	t.Helper()
	srv := httptest.NewServer(channelConnector{protected: r.h, local: http.NotFoundHandler()})
	t.Cleanup(srv.Close)
	endpoint := srv.URL + "/mcp?channel=" + r.name
	hc := &http.Client{Transport: dvcAuth{r.token}}
	var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc}
	if sse {
		tr = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: hc}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "form-reads", Version: "1"}, nil)
	c, err := client.Connect(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// Compare actual SDK catalogs even without a snapshot directory. Opt in
// explicitly to exporting only input schemas in the catalog_stand.py format.
func checkDVCFormSchemas(t *testing.T, r *dvcRoute, route string, stream map[string]*mcp.Tool, names []string) {
	t.Helper()
	sse, err := formReadClient(t, t.Context(), r, true).ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	schemas := func(tools map[string]*mcp.Tool) object {
		out := object{}
		for name, tool := range tools {
			out[name] = tool.InputSchema
		}
		return out
	}
	a, b := schemas(stream), schemas(catalogNames(t, sse.Tools, names))
	if !reflect.DeepEqual(a, b) {
		t.Fatal("Streamable HTTP and SSE input schemas differ")
	}
	if root := os.Getenv("TOOLKIT_DVC_SCHEMA_DIR"); root != "" {
		dir := filepath.Join(root, route)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for file, data := range map[string]object{"streamablehttp_client.json": a, "sse_client.json": b} {
			raw, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, file), raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestDVCFormReadNegotiation(t *testing.T) {
	for _, mode := range []string{"legacy", "no-cap", "cap-only", "partial", "missing-schema", "new"} {
		t.Run(mode, func(t *testing.T) {
			h := testDVCHub(t)
			if mode == "missing-schema" {
				delete(h.index, "get_screenshot")
			}
			w := localDVC(t, h)
			m := formReadHello()
			if mode == "legacy" || mode == "no-cap" {
				m.Caps = dvcCaps
			}
			if mode == "legacy" || mode == "cap-only" {
				m.Tools = m.Tools[:3]
			}
			if mode == "partial" {
				m.Tools = append(m.Tools[:4], "unknown", "catalog_probe", "set_approval_mode")
			}
			want := m.Tools[:3]
			if mode == "new" {
				want = m.Tools
			} else if mode == "partial" {
				want = m.Tools[:4]
			}
			sendDVC(t, w, dHello, m)
			welcome := receiveDVC(t, w, dWelcome)
			if fmt.Sprint(welcome["tools"]) != fmt.Sprint(want) ||
				slices.Contains(welcome["caps"].([]any), any("form_reads_v1")) != (len(want) > 3) ||
				fmt.Sprint(welcome["required"]) != fmt.Sprint(dvcCaps) {
				t.Fatal(mode, welcome["tools"], welcome["caps"])
			}
			gen := welcome["generation"].(string)
			sendDVC(t, w, dBound, object{"binding_id": m.Binding, "generation": gen, "proxy_id": h.proxy})
			readyDVC(t, h, w, gen)
			c := clientDVC(t, h, m.Channel)
			list, err := c.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			names := strings.Fields("execute_query get_metadata execute_code_operation get_operation get_operation_by_request_id get_channel_status list_channels")
			names = append(names, want[3:]...)
			tools := catalogNames(t, list.Tools, names)
			switch mode {
			case "new":
				checkDVCFormSchemas(t, h.routes[m.Channel], "dvc-reads", tools, names)
			case "legacy":
				checkDVCFormSchemas(t, h.routes[m.Channel], "dvc-legacy", tools, names)
			}
			for _, name := range []string{"get_screenshot", "set_approval_mode", "catalog_probe"} {
				if slices.Contains(want, name) {
					continue
				}
				if _, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: object{}}); err == nil || !strings.Contains(err.Error(), "unknown tool") {
					t.Fatalf("unsupported %s: %v", name, err)
				}
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
			sendDVC(t, w, dClose, object{"generation": gen})
			receiveDVC(t, w, dClosed)
		})
	}
}

// Build expectations from the common catalog, never from the route allowlist.
// The native offer must include precisely the same diagnostic commands.
func diagnosticHello(t *testing.T, h *dvcHub) dvcHello {
	t.Helper()
	header, err := os.ReadFile("../native_components/MCPHttpTransport/src/dvc_result.h")
	if err != nil {
		t.Fatal(err)
	}
	_, part, ok := strings.Cut(string(header), "diagnosticTools={")
	raw, _, end := strings.Cut(part, "};")
	var names []string
	if !ok || !end || json.Unmarshal([]byte("["+raw+"]"), &names) != nil {
		t.Fatal("native diagnostics list")
	}
	m := formReadHello()
	for _, name := range names {
		m.Tools = append(m.Tools, name)
		m.Caps = append(m.Caps, "diag_"+name)
	}
	if !slices.Equal(names, dvcDiagnostics) {
		t.Fatal("native and proxy negotiation order differs")
	}
	for name, d := range h.index {
		if (d.Scope == "diagnostic") != slices.Contains(names, name) {
			t.Fatal("missing or unexpected native diagnostic", name)
		}
	}
	return m
}

func TestDVCFormReadDispatch(t *testing.T) {
	ref := object{"_objectRef": true, "ТипОбъекта": "Справочник.Номенклатура", "УникальныйИдентификатор": uuid.NewString()}
	link := "e1cib/data/Справочник.Номенклатура?ref=" + strings.Repeat("a", 32)
	cases := []struct {
		name      string
		good, bad object
	}{
		{"inspect_document", object{"link": link}, object{}},
		{"compare_objects", object{"mode": "capture", "right": link, "fields": []string{"Дата"}, "match": "multiset"}, object{}},
		{"analyze_query", object{"query": "ВЫБРАТЬ 42"}, object{}},
		{"inspect_form", object{}, object{"limit": 0}},
		{"get_background_jobs", object{"start": "2026-12-30", "end": "2026-12-31"}, object{}},
		{"explain_access", object{"metadata_object": "Справочник.Номенклатура", "roles_filter": []string{"ПолныеПрава"}, "rights_filter": []string{"Чтение"}}, object{}},
		{"get_event_log", object{"levels": []string{"Error"}}, object{"levels": []string{"Unknown"}}},
		{"get_object_by_link", object{"link": link}, object{"link": "bad"}},
		{"get_link_of_object", object{"object_description": ref}, object{"object_description": object{}}},
		{"find_references_to_object", object{"target_object_description": ref, "search_scope": []string{"catalogs"}}, object{"target_object_description": ref, "search_scope": []string{"invalid"}}},
		{"get_access_rights", object{"metadata_object": "Справочник.Номенклатура"}, object{"metadata_object": ""}},
		{"get_bsl_syntax_help", object{"keywords": []string{"Структура"}}, object{"keywords": []string{}}},
		{"get_screenshot", object{"target": "toolkit"}, object{"target": "toolkit", "form_name": "other"}},
	}
	for _, protocol := range []string{"stream", "sse"} {
		t.Run(protocol, func(t *testing.T) {
			h := testDVCHub(t)
			if protocol == "sse" {
				h.connectMonitor(testDVCMonitor(t, false, nil))
			}
			w := localDVC(t, h)
			m := diagnosticHello(t, h)
			gen := boundDVC(t, h, w, m, nil)
			readyDVC(t, h, w, gen)
			r := h.routes[m.Channel]
			ctx, cancel := context.WithTimeout(t.Context(), 36*time.Second)
			defer cancel()
			c := formReadClient(t, ctx, r, protocol == "sse")
			list, err := c.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			r.mu.Lock()
			pub := r.publicationLocked()
			r.mu.Unlock()
			tools := catalogNames(t, list.Tools, slices.Clone(pub.Names))
			for i, tc := range cases {
				tool, def := tools[tc.name], h.index[tc.name]
				if tool == nil || !reflect.DeepEqual(catalogObject(t, def.InputSchema), tool.InputSchema) ||
					!reflect.DeepEqual(catalogObject(t, def.OutputSchema), tool.OutputSchema) {
					t.Fatal("schema mismatch", tc.name)
				}
				for _, bad := range []object{tc.bad, {"request_id": "other"}} {
					if got := catalogCall(t, c, tc.name, bad); got["success"] != false || !strings.HasPrefix(fmt.Sprint(got["error"]), "invalid_params") {
						t.Fatal(tc.name, got)
					}
				}
				dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", i)
				done := make(chan error, 1)
				var result *mcp.CallToolResult
				go func() {
					var err error
					result, err = c.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: tc.good})
					done <- err
				}()
				req := receiveDVC(t, w, dRequest)
				job := req["job"].(object)
				expected := catalogObject(t, tc.good)
				if invalid := def.prepare(expected); invalid != nil {
					t.Fatal(tc.name, invalid)
				}
				if job["tool"] != tc.name || job["id"] != req["operation_id"] || req["origin"] != gen ||
					!reflect.DeepEqual(job["params"], catalogObject(t, expected)) {
					t.Fatal("wrong dispatch", tc.name, job)
				}
				body := object{"id": req["operation_id"], "success": true}
				switch tc.name {
				case "get_screenshot":
					body["image_base64"], body["mime_type"] = "UE5H", "image/png"
				case "get_link_of_object":
					body["data"] = link
				case "get_object_by_link":
					body["data"] = ref
				case "find_references_to_object":
					body["data"] = object{"coverage": "partial", "truncated": true, "hits": []any{}, "candidates_not_checked": 2}
				default:
					body["data"] = []object{{"Ответ": tc.name}}
				}
				raw, _ := json.Marshal(body)
				out := keyDVC(req)
				out["generation"], out["body"], out["digest"] = gen, body, fmt.Sprintf("%x", sha256.Sum256(raw))
				sendDVC(t, w, dResult, out)
				if ack := receiveDVC(t, w, dAck); ack["digest"] != out["digest"] || ack["operation_id"] != req["operation_id"] {
					t.Fatal("wrong ACK", tc.name)
				}
				readyDVC(t, h, w, gen)
				if err := <-done; err != nil || result.IsError {
					t.Fatal(tc.name, err)
				}
				checkCatalogResponse(t, tool, result)
				if tc.name == "get_screenshot" {
					picture, ok := result.Content[0].(*mcp.ImageContent)
					if !ok || picture.MIMEType != "image/png" || string(picture.Data) != "PNG" {
						t.Fatal("lost screenshot")
					}
				} else {
					delete(body, "id")
					if !reflect.DeepEqual(result.StructuredContent.(object)["result"], catalogObject(t, body)) {
						t.Fatal("wrong result", tc.name)
					}
				}
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery WHERE digest IS NOT NULL", len(cases))
			dispatchCount(t, h.j, "SELECT count(*) FROM operations WHERE internal_read=1 AND ack_pending=0", len(cases))
			if _, err := h.j.db.Exec("UPDATE operations SET expires=0"); err != nil {
				t.Fatal(err)
			}
			if _, err := h.j.sweep(); err != nil {
				t.Fatal(err)
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
			dispatchCount(t, h.j, "SELECT count(*) FROM operations", 0)
			sendDVC(t, w, dClose, object{"generation": gen})
			receiveDVC(t, w, dClosed)
		})
	}
}

func TestDVCFormReadHandoff(t *testing.T) {
	h := testDVCHub(t)
	h.connectMonitor(testDVCMonitor(t, false, nil))
	m := formReadHello()
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, m, nil)
	r := h.routes[m.Channel]
	checkPublication := func(extended bool) {
		t.Helper()
		r.mu.Lock()
		pub := r.publicationLocked()
		r.mu.Unlock()
		if pub.contains("get_event_log") != extended || !pub.contains("get_operation") {
			t.Fatal("wrong monitor publication", pub.Names)
		}
	}
	checkPublication(false)
	pending := clientDVC(t, h, m.Channel)
	readyDVC(t, h, w, gen)
	checkPublication(true)
	stale := clientDVC(t, h, m.Channel)
	staleSSE := formReadClient(t, t.Context(), r, true)
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
	checkPublication(false)
	offline := clientDVC(t, h, m.Channel)

	// Even with the same capabilities and binding, an old SDK session
	// cannot issue a form read to a different live generation.
	*m.Resume = true
	for _, extended := range []bool{true, false} {
		m.Attempt = uuid.NewString()
		if !extended {
			m.Caps, m.Tools = dvcCaps, m.Tools[:3]
		}
		w = localDVC(t, h)
		gen = boundDVC(t, h, w, m, nil)
		readyDVC(t, h, w, gen)
		checkPublication(extended)
		for _, c := range []*mcp.ClientSession{pending, stale, staleSSE, offline} {
			if _, err := c.ListTools(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "consumer_changed") {
				t.Fatal("stale catalog accepted", err)
			}
			name := "get_metadata"
			if c == stale || c == staleSSE {
				name = "get_event_log"
			}
			if got := catalogCall(t, c, name, object{}); got["error"] != "consumer_changed" {
				t.Fatal("stale invocation", got)
			}
		}
		fresh := clientDVC(t, h, m.Channel)
		list, err := fresh.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(list.Tools, func(tool *mcp.Tool) bool { return tool.Name == "get_event_log" }) != extended {
			t.Fatal("fresh SDK catalog differs from the negotiated form")
		}
		dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
		sendDVC(t, w, dClose, object{"generation": gen})
		receiveDVC(t, w, dClosed)
		checkPublication(false)
	}
}

func TestDVCBindingDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope []string
		count float64
	}{
		{"selected", nil, 1}, {"empty", []string{}, 0}, {"other", []string{"test-b"}, 0}, {"allowed", []string{"test-a", "test-b"}, 1}, {"all", []string{"*"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := testDVCHub(t)
			h.discovery = tc.scope
			m := formReadHello()
			w := localDVC(t, h)
			gen := boundDVC(t, h, w, m, nil)
			readyDVC(t, h, w, gen)
			r := h.routes[m.Channel]
			for _, sse := range []bool{false, true} {
				c := formReadClient(t, t.Context(), r, sse)
				got := catalogCall(t, c, "list_channels", object{})
				if got["success"] != true || got["channel_count"] != tc.count || len(got["groups"].([]any)) != int(tc.count) || len(got["ungrouped"].([]any)) != 0 {
					t.Fatal("unexpected discovery scope", tc.name)
				}
				raw, _ := json.Marshal(got)
				if strings.Contains(string(raw), "test-b") || strings.Contains(string(raw), m.Binding) || strings.Contains(string(raw), m.Instance) || strings.Contains(string(raw), m.Principal) || strings.Contains(string(raw), m.DB) != (tc.count == 1) {
					t.Fatal("wrong scope, binding or instance disclosed")
				}
				if tc.count == 1 {
					row := got["groups"].([]any)[0].(object)["channels"].([]any)[0].(object)
					if row["name"] != m.Channel || row["session_count"] != float64(1) || row["transport"] != "rdp_dvc" {
						t.Fatal("bad DVC summary")
					}
				}
				if catalogCall(t, c, "list_channels", object{"channel": "test-b"})["error"] != "invalid_params" {
					t.Fatal("unexpected selector accepted")
				}
			}
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
			sendDVC(t, w, dClose, object{"generation": gen})
			receiveDVC(t, w, dClosed)
		})
	}
}
