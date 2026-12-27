package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func inventoryEvent(name string, at time.Time, mode, build string, names ...string) callEvent {
	return callEvent{Channel: name, Stage: "catalog", At: at, catalog: &catalogObservation{
		toolPublication: toolPublication{Mode: mode, Names: names}, Version: "0.2.0", Build: build,
	}}
}

func inventoryFor(t *testing.T, h *callHistory, q url.Values) *catalogReport {
	t.Helper()
	q.Set("inventory", "1")
	return readMonitor(t, h, "stats", q)["inventory"].(*catalogReport)
}

func TestInventoryChanges(t *testing.T) {
	h := testHistory(t, map[string]channelInfo{"a": {Project: "p"}, "b": {}})
	at := time.Now().UTC()
	prev := readMonitor(t, h, "stats", nil)["version"].(string)
	file := inventoryEvent("a", at, "file", "26.D26.P06", "execute_query", "get_metadata")
	file.catalog.Ready = new(bool)
	h.flush([]callEvent{file})
	q := url.Values{"channel": {"a"}, "tool": {"execute_query"}}
	before := inventoryFor(t, h, q).Intervals[0]
	if before.Listed != nil || before.Ready == nil || *before.Ready || *before.Tools[0].Calls != 0 {
		t.Fatal(before)
	}
	file.At = at.Add(time.Second)
	file.catalog.Listed = true
	ready := true
	file.catalog.Ready = &ready
	h.flush([]callEvent{file})
	if _, code := h.read(t.Context(), "/ui/log", url.Values{"version": {prev}}); code != 200 {
		t.Fatal("refresh changed the calls snapshot", code)
	}
	if len(inventoryFor(t, h, q).Intervals) != 1 {
		t.Fatal("tools/list or readiness split the interval")
	}
	// A changed build and then a different catalog, with the same channel.
	mid, last := at.Add(2*time.Second), at.Add(3*time.Second)
	b := inventoryEvent("a", mid, "file", "26.D26.P07", "execute_query", "get_metadata")
	b.catalog.EPF = "26.D26.P06"
	empty := inventoryEvent("a", last, "host", "26.D26.P07", []string{}...)
	h.flush(append([]callEvent{b, empty}, sampleCall("a", "error", mid, nil)...))
	report := inventoryFor(t, h, q)
	if report.Partial || len(report.Intervals) != 3 {
		t.Fatal(report)
	}
	rows := report.Intervals
	if rows[0].Tools[0].State != "absent" || rows[0].Tools[0].Calls != nil || rows[0].To != nil {
		t.Fatal(rows[0])
	}
	if rows[1].EPF != b.catalog.EPF || *rows[1].Tools[0].Calls != 1 || !rows[1].To.Equal(last) {
		t.Fatal(rows[1])
	}
	if rows[2].Build != file.catalog.Build || rows[2].EPF != "" || *rows[2].Tools[0].Calls != 0 || rows[2].Listed == nil || !*rows[2].Ready || !rows[2].To.Equal(mid) {
		t.Fatal(rows[2])
	}
	q.Set("to", mid.Format(time.RFC3339Nano))
	if v := inventoryFor(t, h, q); len(v.Intervals) != 1 || *v.Intervals[0].Tools[0].Calls != 0 {
		t.Fatal("end must be exclusive", v)
	}
	q.Del("to")
	q.Set("outcome", "success")
	if *inventoryFor(t, h, q).Intervals[1].Tools[0].Calls != 0 {
		t.Fatal("mismatched outcome filter")
	}
	q.Set("channel", "b")
	missing := inventoryFor(t, h, q)
	if !missing.Partial || len(missing.Intervals) != 1 || missing.Intervals[0].Tools[0].State != "unknown" || missing.Intervals[0].Tools[0].Calls != nil {
		t.Fatal(missing)
	}
}

func TestInventoryVisibilityAndHandoff(t *testing.T) {
	const private = "dvc:private-binding"
	h := testHistory(t, map[string]channelInfo{"a": {linkedKey: private, Project: "p"}})
	at := time.Now().UTC()
	dvc := inventoryEvent("a", at.Add(time.Second), "dvc", "26.D26.P06", "get_metadata")
	dvc.sourceKey = private
	start := inventoryEvent("a", at, "file", "26.D26.P06", "execute_query", "get_metadata")
	again := start
	again.At = at.Add(2 * time.Second)
	fake := inventoryEvent("a", at.Add(3*time.Second), "unrelated", "26.D26.P06", "execute_query")
	fake.sourceKey = "not-permitted"
	h.flush([]callEvent{start, dvc, again, fake, inventoryEvent("hidden", at, "hidden", "", "private")})
	q := url.Values{"tool": {"execute_query"}, "project": {"p"}}
	v := inventoryFor(t, h, q)
	if len(v.Intervals) != 3 || v.Intervals[1].Tools[0].State != "absent" || !v.Intervals[1].To.Equal(again.At) || !v.Intervals[2].To.Equal(dvc.At) {
		t.Fatal(v)
	}
	raw, _ := json.Marshal(v)
	if strings.Contains(string(raw), private) {
		t.Fatal("storage key escaped")
	}
	only := map[string]channelInfo{"a": {Project: "p"}}
	h.extra.Store(&only)
	h.flush([]callEvent{dvc})
	v = inventoryFor(t, h, q)
	for _, i := range v.Intervals {
		if i.Mode == "dvc" {
			t.Fatal("old binding exposed")
		}
	}
	q.Set("project", "other")
	if len(inventoryFor(t, h, q).Intervals) != 0 {
		t.Fatal("project filter")
	}
	only = map[string]channelInfo{"a": {obsolete: true}}
	h.extra.Store(&only)
	if len(inventoryFor(t, h, url.Values{}).Intervals) != 0 {
		t.Fatal("obsolete channel")
	}
}

func TestInventoryLegacyAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "calls.sqlite3")
	scope := map[string]channelInfo{"a": {}}
	h := openHistory(path, scope, defaultLimits)
	start := time.Now().UTC()
	h.flush(sampleCall("a", "success", start, nil))
	h.close()
	// Use a copy with the pre-migration tables and a real call.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("DROP TABLE tool_intervals"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	h = openHistory(path, scope, defaultLimits)
	q := url.Values{"tool": {"execute_query"}}
	if v := inventoryFor(t, h, q); !v.Partial || v.Intervals[0].Tools[0].State != "unknown" {
		t.Fatal(v)
	}
	if readMonitor(t, h, "log", nil)["count"] != 1 {
		t.Fatal("lost call")
	}
	h.flush([]callEvent{inventoryEvent("a", time.Now(), "file", "", "execute_query")})
	h.close()
	h = openHistory(path, scope, defaultLimits)
	defer h.close()
	now := time.Now().UTC()
	h.flush([]callEvent{inventoryEvent("a", now, "http", "", "get_metadata")})
	q.Set("from", start.Format(time.RFC3339Nano))
	v := inventoryFor(t, h, q)
	if !v.Partial || len(v.Intervals) < 3 || v.Intervals[0].Mode != "http" || v.Intervals[len(v.Intervals)-1].Tools[0].State != "unknown" {
		t.Fatal(v)
	}
	for _, i := range v.Intervals {
		if i.Mode == "file" && (i.To == nil || i.To.After(now) || *i.Tools[0].Calls != 0) {
			t.Fatal("history reconstructed", i)
		}
	}
	if readMonitor(t, h, "log", nil)["count"] != 1 {
		t.Fatal("catalog created a call")
	}
}

// Start run() with an old configuration with no monitor key or new fields.
// No MCP client, form, debugger or transport heartbeat is needed to see zero.
func TestInventoryStartup(t *testing.T) {
	for _, debug := range []bool{false, true} {
		mode, n := "file", 19
		if debug {
			mode, n = "file_debug", 38
		}
		t.Run(mode, func(t *testing.T) {
			base := strings.Split(startCatalogProxyConfig(t, t.TempDir(), debug, object{}), "/mcp?")[0]
			read := func() catalogReport {
				t.Helper()
				resp, err := http.Get(base + "/ui/stats?inventory=1&channel=file-a")
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var data struct {
					Inventory catalogReport
					Totals    struct{ Count int }
				}
				if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&data) != nil || data.Totals.Count != 0 {
					t.Fatal("startup stats", resp.Status)
				}
				return data.Inventory
			}
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(25 * time.Millisecond) {
				r := read()
				if len(r.Intervals) == 1 && r.Intervals[0].Mode == mode {
					i := r.Intervals[0]
					if len(i.Tools) != n || i.Listed != nil || i.Ready == nil || *i.Ready {
						t.Fatal(i)
					}
					for _, tool := range i.Tools {
						if tool.State != "published" || tool.Calls == nil || *tool.Calls != 0 {
							t.Fatal(tool)
						}
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("startup catalog", r)
				}
			}
			if os.Getenv("TOOLKIT_TEST_BROWSER") == "1" {
				cmd := exec.CommandContext(t.Context(), "node", "verify_monitor_inventory.cjs", base, mode)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
			}
		})
	}
}

func TestInventoryOfflineHandoff(t *testing.T) {
	reg, hub := openUnifiedStand(t, t.TempDir())
	h := testHistory(t, reg.monitor.channels)
	reg.monitor.history = h
	hello := testHello()
	wire := localDVC(t, hub)
	gen := boundDVC(t, hub, wire, hello, nil)
	readyDVC(t, hub, wire, gen)
	sendDVC(t, wire, dClose, object{"generation": gen})
	receiveDVC(t, wire, dClosed)
	name := hello.Channel
	srv := httptest.NewServer(channelConnector{registry: reg, protected: hub, local: http.NotFoundHandler()})
	defer srv.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "inventory", Version: "1"}, nil)
	connect := func(n int) {
		t.Helper()
		s, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp?channel=" + name,
			HTTPClient: &http.Client{Transport: dvcAuth{hub.routes[name].token}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		list, err := s.ListTools(t.Context(), nil)
		if err != nil || len(list.Tools) != n {
			t.Fatal("list", n, list, err)
		}
		catalogCall(t, s, "get_channel_status", object{})
	}
	attempt := uuid.NewString()
	if _, why := reg.bind(name, hello.DB, hello.Instance, attempt, true, time.Now()); why != "" {
		t.Fatal(why)
	}
	connect(19)
	if why := reg.leave(name, hello.Instance, attempt, reg.receipt(name, hello.Instance, attempt), true); why != "released" {
		t.Fatal(why)
	}
	// A fresh client gets the base DVC tools before another form arrives.
	connect(7)
	q := url.Values{"channel": {name}, "tool": {"get_channel_status"}}
	for deadline := time.Now().Add(4 * time.Second); ; time.Sleep(15 * time.Millisecond) {
		v := inventoryFor(t, h, q)
		if readMonitor(t, h, "log", q)["count"] == 2 {
			count := map[string]int{}
			for _, i := range v.Intervals {
				if i.Listed != nil && i.Tools[0].Calls != nil {
					count[i.Mode] += *i.Tools[0].Calls
				}
			}
			if count["dvc"] == 1 && count["file"] == 1 && v.Intervals[0].Mode == "dvc" {
				break
			}
		}
		if time.Now().After(deadline) {
			raw, _ := json.Marshal(v)
			t.Fatal(string(raw))
		}
	}
}

func TestInventoryGapsAndLimits(t *testing.T) {
	h := testHistory(t, map[string]channelInfo{"a": {}})
	q := url.Values{"tool": {"execute_query"}}
	base := time.Now().UTC()
	events := make([]callEvent, 0, 201)
	for i := 0; i < 201; i++ {
		mode := []string{"http", "file"}[i%2]
		events = append(events, inventoryEvent("a", base.Add(time.Duration(i)*time.Millisecond), mode, "", "execute_query"))
	}
	h.flush(events[:200])
	if v := inventoryFor(t, h, q); v.Truncated || len(v.Intervals) != 200 {
		t.Fatal("false truncation", v)
	}
	h.flush(events[200:])
	if v := inventoryFor(t, h, q); !v.Truncated || len(v.Intervals) != 200 {
		t.Fatal("missing bound", v)
	}
	q.Set("to", base.Add(-time.Hour).Format(time.RFC3339Nano))
	if v := inventoryFor(t, h, q); !v.Partial || len(v.Intervals) != 1 || !v.Intervals[0].To.After(v.Intervals[0].From) {
		t.Fatal("prehistory", v)
	}
	q.Set("to", time.Unix(0, 0).UTC().Format(time.RFC3339))
	if len(inventoryFor(t, h, q).Intervals) != 0 {
		t.Fatal("empty upper bound")
	}
	q.Del("to")
	q.Set("from", base.Add(200*time.Millisecond).Format(time.RFC3339Nano))
	h.gap.Store(base.Add(time.Second).UnixNano())
	if v := inventoryFor(t, h, q); !v.Partial || v.Intervals[0].Tools[0].Calls != nil {
		t.Fatal("gap counted as zero", v)
	}
	h.flush(sampleCall("a", "success", base.Add(2*time.Second), nil))
	if v := inventoryFor(t, h, q); !v.Partial || *v.Intervals[0].Tools[0].Calls != 1 {
		t.Fatal("lost evidence after gap", v)
	}
	q.Set("tool", strings.Repeat("x", 129))
	if _, code := h.read(t.Context(), "/ui/stats", q); code != 400 {
		t.Fatal(code)
	}
}

func TestInventoryRetention(t *testing.T) {
	h := testHistory(t, map[string]channelInfo{"a": {}})
	now := time.Now().UTC()
	events := []callEvent{
		inventoryEvent("a", now.Add(-32*24*time.Hour), "file", "old", "get_metadata"),
		inventoryEvent("a", now.Add(-31*24*time.Hour), "http", "past", "get_metadata"),
		inventoryEvent("a", now, "file", "new", "get_metadata"),
	}
	h.flush(append(events, sampleCall("a", "active", now, nil)...))
	h.flush(nil)
	count := func(want int) {
		t.Helper()
		var n int
		if err := h.db.QueryRow("SELECT count(*) FROM tool_intervals").Scan(&n); err != nil || n != want {
			t.Fatal(n, want, err)
		}
	}
	count(2)
	if err := h.prune(true); err != nil {
		t.Fatal(err)
	}
	count(1)
	if h.gapTime() == nil || readMonitor(t, h, "log", nil)["count"] != 1 {
		t.Fatal("silent loss or removed active call")
	}
	// If the history process disappears, startup must not stretch the
	// interval to the next launch. Simulate that migration step in-place.
	if _, err := h.db.Exec(historySchema); err != nil {
		t.Fatal(err)
	}
	var end int64
	if err := h.db.QueryRow("SELECT ended FROM tool_intervals").Scan(&end); err != nil || end != now.UnixNano()+1 {
		t.Fatal(end, err)
	}
}
