package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func managementFixture(t *testing.T) (*proxyMonitor, *lane, *atomic.Int32) {
	l := newLane("demo")
	l.registration.database = strings.Repeat("a", 64)
	l.configuredHTTP = true
	l.registration.touch("form", "attempt", time.Now())
	scope := map[string]channelInfo{"demo": {Connection: "http"}, "second": {Connection: "http"}}
	other := newLane("second")
	var calls atomic.Int32
	apply := func(target *lane, _ string) bool { calls.Add(1); target.epoch++; return true }
	m := &proxyMonitor{management: true, usePassword: true, password: &monitorPassword{}, token: "session", expires: time.Now().Add(time.Hour),
		host: "127.0.0.1:6200", history: testHistory(t, scope), channels: scope, databaseLabels: map[string]string{l.registration.database: "Тестовая база"},
		lookup: func(name string) *lane {
			if name == "second" {
				return other
			}
			return l
		},
		actions: map[string]channelAction{"reset": {applyLocked: apply}, "delete": {applyLocked: apply}}}
	m.configPath = filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(m.configPath, []byte(`{"channels":["demo"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	return m, l, &calls
}

func TestManagementAccess(t *testing.T) {
	m, l, calls := managementFixture(t)
	origin := "http://" + m.host
	request := func(method, action, source, token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, origin+"/ui/"+action, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", source)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		m.ServeHTTP(w, r)
		return w
	}
	post := func(action, name, id string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(object{"channel": name, "confirmation": id})
		return request("POST", action, origin, "session", string(b))
	}
	check := func(w *httptest.ResponseRecorder, code int) {
		t.Helper()
		if w.Code != code {
			t.Fatal(w.Code, code, w.Body.String())
		}
	}
	preview := func(action string) string {
		w := post(action, "demo", "")
		check(w, 200)
		var v object
		if json.Unmarshal(w.Body.Bytes(), &v) != nil || v["database_label"] != "Тестовая база" || v["forms"] != float64(1) {
			t.Fatal(v)
		}
		return v["confirmation"].(string)
	}
	for _, action := range []string{"reset", "delete"} {
		m.management = false
		check(post(action, "demo", ""), 403)
		m.management = true
		open, _, applied := managementFixture(t)
		open.usePassword, open.password, open.token = false, nil, ""
		m, open = open, m
		noLogin := func(origin, id string) *httptest.ResponseRecorder {
			body, _ := json.Marshal(object{"channel": "demo", "confirmation": id})
			return request("POST", action, origin, "", string(body))
		}
		check(noLogin("", ""), 403)
		w := noLogin(origin, "")
		check(w, 200)
		var result object
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		confirmation := result["confirmation"].(string)
		check(noLogin(origin, confirmation), 200)
		check(noLogin(origin, confirmation), 409)
		if applied.Load() != 1 {
			t.Fatal(applied.Load())
		}
		m = open
		body := `{"channel":"demo"}`
		check(request("GET", action, origin, "session", body), 405)
		check(request("POST", action, "", "session", body), 403)
		check(request("POST", action, "https://example.invalid", "session", body), 403)
		check(request("POST", action, origin, "", body), 403)
		check(request("POST", action, origin, "bad", body), 401)
		check(request("POST", action, origin, "session", `{"channel":"demo","force":true}`), 400)
		check(post(action, "hidden", ""), 404)
		id := preview(action)
		check(post(action, "second", id), 409)
		check(post(action, "demo", id), 409)
		id = preview(action)
		p := m.previews[id]
		p.expires = time.Now().Add(-time.Second)
		m.previews[id] = p
		check(post(action, "demo", id), 409)
	}
	check(post("delete", "demo", preview("reset")), 409)
	l.fileChannel = true
	l.directory = "first"
	l.presence.session = "first"
	l.presence.forms = map[string]formObservation{"one": {seen: time.Now()}}
	l.diag.waiters = map[*job]time.Time{&job{id: "old"}: time.Now()}
	fileID := preview("reset")
	l.diag.waiters = map[*job]time.Time{&job{id: "new"}: time.Now()}
	check(post("reset", "demo", fileID), 409)
	fileID = preview("reset")
	l.directory = "second"
	check(post("reset", "demo", fileID), 409)
	l.fileChannel = false
	l.diag.waiters = nil
	l.directory = ""
	id := preview("delete")
	if err := os.WriteFile(m.configPath, []byte(`{"channels":["demo","new"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	check(post("delete", "demo", id), 409)
	id = preview("reset")
	m.expires = time.Now()
	check(post("reset", "demo", id), 401)
	m.expires = time.Now().Add(time.Hour)
	l.epoch++
	check(post("reset", "demo", id), 409)
	id = preview("reset")
	l.registration.touch("form", "new", time.Now())
	check(post("reset", "demo", id), 409)
	l.active = &job{id: "one", args: object{"param": "secret"}}
	id = preview("reset")
	l.active = &job{id: "two"}
	check(post("reset", "demo", id), 409)
	id = preview("reset")
	l.active.dispatched = true
	check(post("reset", "demo", id), 409)
	if calls.Load() != 0 {
		t.Fatal("unexpected action")
	}
	id = preview("reset")
	l.registration.touch("form", "new", time.Now())
	codes := make(chan int, 2)
	for range 2 {
		go func() { codes <- post("reset", "demo", id).Code }()
	}
	first, second := <-codes, <-codes
	if min(first, second) != 200 || max(first, second) != 409 || calls.Load() != 1 {
		t.Fatal(first, second, calls.Load())
	}
	var count int
	if err := m.history.db.QueryRow("SELECT count(*) FROM channel_actions WHERE channel='demo' AND action='reset' AND forms=1 AND awaiting=1 AND outcome='accepted'").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	id = preview("reset")
	if _, err := m.history.db.Exec("DROP TABLE channel_actions"); err != nil {
		t.Fatal(err)
	}
	check(post("reset", "demo", id), 503)
	if calls.Load() != 1 {
		t.Fatal("action without audit")
	}
}

func TestManagementDVC(t *testing.T) {
	m, _, calls := managementFixture(t)
	r := &dvcRoute{name: "remote", db: "private-db", active: &dvcSession{gen: "first"}}
	m.channels["remote"] = channelInfo{dvc: r}
	m.actions["reset"] = channelAction{
		dvcVersionLocked: func(r *dvcRoute) (string, bool) { return r.stage, true },
		dvcResetLocked:   func(r *dvcRoute) bool { calls.Add(1); return true },
	}
	r.stage = "one"
	request := func(id string, want int) string {
		data, _ := json.Marshal(object{"channel": "remote", "confirmation": id})
		req := httptest.NewRequest("POST", "http://"+m.host+"/ui/reset", strings.NewReader(string(data)))
		req.Header.Set("Origin", "http://"+m.host)
		req.Header.Set("Authorization", "Bearer session")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		m.ServeHTTP(w, req)
		if w.Code != want || strings.Contains(w.Body.String(), r.db) {
			t.Fatal(w.Code, w.Body.String())
		}
		var v object
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		token, _ := v["confirmation"].(string)
		return token
	}
	id := request("", 200)
	r.active = &dvcSession{gen: "second"}
	request(id, 409)
	id = request("", 200)
	r.stage = "changed"
	request(id, 409)
	request(request("", 200), 200)
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
}

func TestManagementBrowser(t *testing.T) {
	if os.Getenv("OVERVIEW_BROWSER") != "1" {
		t.Skip("requires Chrome and Playwright")
	}
	m, _, calls := managementFixture(t)
	m.password = parseMonitorPassword(hashMonitorPassword([]byte("demo-password")))
	serve := func(m *proxyMonitor) string {
		srv := httptest.NewUnstartedServer(m)
		m.host = srv.Listener.Addr().String()
		srv.Start()
		t.Cleanup(srv.Close)
		return srv.URL
	}
	view, _, _ := managementFixture(t)
	view.management = false
	view.usePassword = false
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "verify_management.cjs", serve(m), serve(view))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
}
