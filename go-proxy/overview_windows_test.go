package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestOverviewLabels(t *testing.T) {
	id := strings.Repeat("a", 64)
	cfg := defaultSettings()
	cfg.Channels = []string{"visible"}
	for _, labels := range []map[string]string{{"abc": "Демо"}, {id: "  "}, {id: "<script>"}, {id: strings.Repeat("я", 121)}} {
		cfg.Monitor.DatabaseLabels = labels
		if _, err := monitorChannels(cfg); err == nil {
			t.Fatal("invalid label accepted")
		}
	}
	cfg.Monitor.DatabaseLabels = map[string]string{id: "База 1 (копия)"}
	scope, err := monitorChannels(cfg)
	if err != nil || len(scope) != 1 {
		t.Fatal(err, scope)
	}
	m := proxyMonitor{databaseLabels: cfg.Monitor.DatabaseLabels}
	groups := map[string]int{}
	a, b, c, empty := object{}, object{}, object{}, object{}
	m.groupDatabase(a, id, groups)
	m.groupDatabase(b, id, groups)
	m.groupDatabase(c, id[:63]+"b", groups)
	m.groupDatabase(empty, "", groups)
	if len(empty) != 0 || a["database_group"] != b["database_group"] || a["database_group"] == c["database_group"] || a["database_label"] != "База 1 (копия)" || c["database_label"] != nil || a["database_id"] != nil {
		t.Fatal(a, b, c, empty)
	}
}

func TestOverviewProjection(t *testing.T) {
	row := channelView("file", channelInfo{}, object{"queued_count": 2, "oldest_queued_seconds": 12.5, "oldest_awaiting_result_seconds": 25.2, "recovery": object{"reason": "file_channel_blocked", "next_action": "inspect_evidence"}})
	fields := object{"client_host": "private-host", "client_ips": []string{"private-address"}, "base": "Пример", "configuration": "Конфигурация", "release": "1.0.0.1"}
	for _, v := range []string{"26.D22.K50", "26.D21.J01", "26.D22.K50", ""} {
		addOverview(row, v, fields)
	}
	raw, _ := json.Marshal(row)
	if strings.Contains(string(raw), "private") || len(row["bases"].([]string)) != 1 || len(row["epf_versions"].([]string)) != 2 || row["unknown_build"] != true || row["oldest_queued_seconds"] != int64(12) || row["oldest_awaiting_result_seconds"] != int64(25) || row["action"] != "inspect_evidence" {
		t.Fatal(row)
	}
}

func TestOverviewBrowser(t *testing.T) {
	if os.Getenv("OVERVIEW_BROWSER") != "1" {
		t.Skip("requires Chrome and Playwright")
	}
	scope := map[string]channelInfo{}
	lanes := map[string]*lane{}
	id := strings.Repeat("a", 64)
	now := time.Now()
	add := func(name, db string, dynamic bool, builds ...string) *lane {
		l := newLane(name)
		l.lastSeen = now
		l.registration.database = db
		l.registration.dynamic = dynamic
		l.configuredHTTP = db != "" && !dynamic
		for _, build := range builds {
			instance := uuid.NewString()
			l.registration.touch(instance, uuid.NewString(), now)
			f := l.registration.forms[instance]
			f.report.build = build
			f.monitor.fields = object{"base": "Одно имя", "configuration": "Тестовая конфигурация", "release": "1.0.0.1"}
			l.registration.forms[instance] = f
		}
		lanes[name] = l
		scope[name] = channelInfo{Connection: "http"}
		return l
	}
	add("alpha", id, false, "26.D23.K52", "26.D22.A00", "")
	add("beta", id, true, "26.D23.K52")
	add("gamma", id[:63]+"b", false, "26.D23.K52")
	add("legacy", "", false)
	add("unknown", "", false).lastSeen = time.Time{}
	stale := add("lost", strings.Repeat("b", 64), false)
	stale.lastSeen = now.Add(-2 * registrationTTL)
	scope["queue"] = channelInfo{Connection: "file"}
	scope["retired"] = channelInfo{Connection: "obsolete", obsolete: true, historyKey: "obsolete:retired"}
	queue := newLane("queue")
	queue.fileChannel = true
	queue.diag.waiters = map[*job]time.Time{new(job): now.Add(-20 * time.Second)}
	lanes["queue"] = queue
	m := &proxyMonitor{history: testHistory(t, scope), channels: scope, lookup: func(name string) *lane { return lanes[name] }, databaseLabels: map[string]string{id: "Одно имя", strings.Repeat("b", 64): "Резервная"}}
	m.configured, m.explicitScope = scope, true
	m.homes = &databaseHomes{}
	m.homes.current.Store(id, databaseHome{"bsp", strings.Repeat("c", 64), 1})
	m.homes.candidates.Store(id, strings.Repeat("d", 64))
	h := testDVCHub(t)
	h.connectMonitor(m)
	for _, name := range []string{"hidden-dvc", "alpha"} {
		hello := testHello()
		hello.Channel = name
		if _, err := h.install(hello, ""); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewUnstartedServer(m)
	m.host = srv.Listener.Addr().String()
	srv.Start()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "verify_overview.cjs", srv.URL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
