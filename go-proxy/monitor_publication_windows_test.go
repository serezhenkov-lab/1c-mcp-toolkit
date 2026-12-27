package main

import (
	"bytes"
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Use the SDK on both endpoints. Stage events before handing them to the
// SQLite writer so a late rename cannot hide a wrong name at call start.
func TestMonitorPublishedNames(t *testing.T) {
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	const secret = "untrusted_tool_0123456789"
	for _, transport := range []string{"Streamable HTTP", "SSE"} {
		for _, mode := range []string{"http", "file", "file_debug", "dvc"} {
			t.Run(mode+"/"+transport, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				m := testDVCMonitor(t, false, nil)
				h := &callHistory{db: m.history.db, scope: m.channels, events: make(chan callEvent, 64)}
				m.history = h
				hc := &http.Client{}
				channel, via := "http", routeHTTP
				var handler http.Handler
				var pub toolPublication
				calls := []string{"get_channel_status", secret}
				switch mode {
				case "dvc":
					hub := testDVCHub(t)
					hub.connectMonitor(m)
					r, err := hub.install(testHello(), "")
					if err != nil {
						t.Fatal(err)
					}
					channel, via = r.name, routeDVC
					hc.Transport = dvcAuth{r.token}
					handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						if !hub.route(channel, w, req) {
							http.NotFound(w, req)
						}
					})
					pub = r.publicationLocked()
					calls = append(calls, "get_operation_by_request_id", "execute_code")
				default:
					if mode != "http" {
						channel, via = "files", routeFile
					}
					l := newLane(channel)
					l.fileChannel, l.monitor = via == routeFile, m
					var d *fileDebugger
					if mode == "file_debug" {
						d = &fileDebugger{lane: l}
						calls = append([]string{"debug_continue", "debug_get_variables", "debug_measure_start", "debug_measure_list"}, calls...)
					} else {
						calls = append(calls, "debug_continue")
						if mode == "http" {
							calls = append(calls, "request_clock_probe")
						}
					}
					server := toolServerWithDebugger(l, nil, defs, nil, d)
					handler = channelMCPHandler(func(*http.Request) *mcp.Server { return server })
					pub = l.publicationLocked()
				}
				if pub.Mode != mode || len(pub.Names) == 0 {
					t.Fatal("missing registration before any client", pub)
				}
				srv := httptest.NewServer(handler)
				defer srv.Close()
				endpoint := srv.URL + "/mcp?channel=" + channel
				var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc}
				if transport == "SSE" {
					tr = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: hc}
				}
				client := mcp.NewClient(&mcp.Implementation{Name: "publication", Version: "1"}, nil)
				session, err := client.Connect(ctx, tr, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer session.Close()
				// Direct call first. A list refresh must not add calls.
				for i, name := range calls {
					if i == 1 || i == 2 {
						list, err := session.ListTools(ctx, nil)
						if err != nil {
							t.Fatal(err)
						}
						names := catalogRoute(t, list.Tools, defs, via, mode == "file_debug")
						if actual := slices.Sorted(maps.Keys(names)); !slices.Equal(pub.Names, actual) {
							t.Fatalf("published %v, SDK %v", pub.Names, actual)
						}
					}
					reply, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: object{}})
					if pub.contains(name) && err != nil {
						t.Fatal(name, err)
					}
					if !pub.contains(name) {
						if err == nil && !reply.IsError {
							t.Fatal("unsupported name succeeded")
						}
						calls[i] = "unknown_tool"
					}
				}
				var batch []callEvent
				var started []string
				registered, listed := false, 0
				for len(h.events) > 0 {
					e := <-h.events
					if e.catalog != nil {
						if e.catalog.Mode != mode || !slices.Equal(pub.Names, e.catalog.Names) || e.Channel != channel {
							t.Fatal("catalog event does not match registration", e.catalog)
						}
						if e.catalog.Listed {
							listed++
						} else {
							registered = true
						}
					} else if e.Stage == "started" {
						if !registered {
							t.Fatal("registration missing before direct call")
						}
						started = append(started, e.Tool)
						if e.Transport != transport || e.Channel != channel {
							t.Fatal(e)
						}
					} else if e.Tool != "" {
						t.Fatal("late tool rename")
					}
					batch = append(batch, e)
				}
				if listed != 2 || !slices.Equal(started, calls) {
					t.Fatalf("lists %d, started %v, want %v", listed, started, calls)
				}
				if err := h.write(batch); err != nil {
					t.Fatal(err)
				}
				var logged []string
				for _, r := range readMonitor(t, h, "log", nil)["calls"].([]callRecord) {
					logged = append(logged, r.Tool)
					if r.Tool == "unknown_tool" && r.Reason != "unknown_tool" || r.Tool == "debug_measure_start" && r.Outcome != "error" {
						t.Fatal(r)
					}
				}
				slices.Sort(calls)
				slices.Sort(logged)
				if !slices.Equal(logged, calls) {
					t.Fatalf("SQLite %v, want %v", logged, calls)
				}
				q := url.Values{"inventory": {"1"}, "channel": {channel}}
				report := readMonitor(t, h, "stats", q)["inventory"].(*catalogReport)
				if len(report.Intervals) != 1 || report.Intervals[0].Listed == nil || report.Intervals[0].Mode != mode {
					t.Fatalf("expected a single listed %s interval, got %+v", mode, report)
				}
				tools := report.Intervals[0].Tools
				if len(tools) != len(pub.Names) {
					t.Fatal("wrong number of published tools", len(tools))
				}
				for i, entry := range tools {
					want := 0
					if slices.Contains(calls, entry.Name) {
						want = 1
					}
					if entry.Name != pub.Names[i] || entry.State != "published" || entry.Calls == nil || *entry.Calls != want {
						t.Fatal("incorrect call count", entry)
					}
				}
				raw, err := os.ReadFile(dbFile(t, h))
				if err != nil || bytes.Contains(raw, []byte(secret)) {
					t.Fatal("unsafe history", err)
				}
			})
		}
	}
}

func TestMonitorHostPublication(t *testing.T) {
	l := newLane("host")
	if l.publicationLocked().Names != nil {
		t.Fatal("inferred a catalog before registration")
	}
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	client := catalogClient(t, toolServer(l, nil, defs, nil))
	original := l.publicationLocked()
	reg, ok := l.register([5]string{"base"}, map[string]bool{"get_metadata": true, "execute_query": true, "unregistered": true})
	if !ok {
		t.Fatal("host registration")
	}
	for _, want := range [][]string{{"execute_query", "get_metadata"}, {}} {
		list, err := client.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		catalogNames(t, list.Tools, want)
		pub := l.publicationLocked()
		if pub.Mode != "host" || pub.Names == nil || !slices.Equal(pub.Names, want) {
			t.Fatal(pub)
		}
		if len(want) > 0 && !l.release(reg["lease"].(string)) {
			t.Fatal("host release")
		}
	}
	if !l.legacy() || !slices.Equal(original.Names, l.publicationLocked().Names) || !original.contains("list_channels") {
		t.Fatal("host filtering mutated registered names")
	}
}
