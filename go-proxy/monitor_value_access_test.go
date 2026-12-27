package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	valueTestChannel = "private-channel"
	valueTestBinding = "dvc:private-binding"
	valueTestToken   = "private-monitor-session"
)

func valueAccessFixture(t *testing.T) (*proxyMonitor, string) {
	t.Helper()
	scope := map[string]channelInfo{valueTestChannel: {Project: "private-project", historyKey: valueTestBinding}}
	m := &proxyMonitor{host: "127.0.0.1:6200", channels: scope, history: testHistory(t, scope),
		usePassword: true, password: &monitorPassword{}, token: valueTestToken, expires: time.Now().Add(time.Hour)}
	key := strings.Repeat("a1", 32)
	c := sampleCall(valueTestChannel, "success", time.Now().UTC(), nil)
	c[0].taskHash = taskDigest(key)
	c[1].Operation, c[1].Job, c[1].Session = "private-operation", "private-job", "private-session"
	m.history.flush(c)
	return m, key
}

func valuePost(m *proxyMonitor, endpoint, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "http://"+m.host+"/ui/agent/"+endpoint, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+valueTestToken)
	r.Header.Set("Content-Type", "application/json")
	return r
}

func valueResponse(t *testing.T, m *proxyMonitor, r *http.Request, status int, key string) object {
	t.Helper()
	w := httptest.NewRecorder()
	m.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s: HTTP %d, want %d", r.URL.Path, w.Code, status)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("agent response may be cached")
	}
	for _, private := range []string{"private-", key, taskDigest(key), taskMetaKey} {
		if strings.Contains(w.Body.String(), private) {
			t.Fatal("private data in agent response")
		}
	}
	if status != 200 {
		return nil
	}
	var out object
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func valueVote(key, rating string) string {
	return `{"task":"` + key + `","channel":"` + valueTestChannel + `","tool":"execute_query","rating":"` + rating + `"}`
}

func TestValueAgentAccess(t *testing.T) {
	m, key := valueAccessFixture(t)
	for _, endpoint := range []string{"feedback", "summary"} {
		t.Run(endpoint, func(t *testing.T) {
			body := valueVote(key, "helped")
			if endpoint == "summary" {
				body = `{"channel":"` + valueTestChannel + `"}`
			}
			post := func(data string, status int) {
				t.Helper()
				valueResponse(t, m, valuePost(m, endpoint, data), status, key)
			}
			m.usePassword = false
			post(body, 403)
			m.usePassword, m.password = true, nil
			post(body, 503)
			m.password, m.expires = &monitorPassword{}, time.Now().Add(-time.Second)
			post(body, 401)
			m.expires = time.Now().Add(time.Hour)
			for _, tc := range []struct {
				header string
				values []string
				status int
			}{
				{"Authorization", nil, 401},
				{"Authorization", []string{"Bearer private-other"}, 401},
				{"Authorization", []string{"Bearer " + valueTestToken, "Bearer private-other"}, 401},
				{"Origin", []string{"http://" + m.host}, 403},
				{"Origin", []string{"https://example.invalid"}, 403},
				{"Sec-Fetch-Site", []string{"same-origin"}, 403},
				{"Content-Type", []string{"text/plain"}, 400},
			} {
				r := valuePost(m, endpoint, body)
				r.Header[tc.header] = tc.values
				valueResponse(t, m, r, tc.status, key)
			}
			r := valuePost(m, endpoint, body)
			r.Method = http.MethodGet
			valueResponse(t, m, r, 405, key)
			r = valuePost(m, endpoint, body)
			r.Host = "localhost:6200"
			valueResponse(t, m, r, 403, key)
			valueResponse(t, m, valuePost(m, endpoint+"?extra=private-value", body), 400, key)
			for name, bad := range map[string]string{
				"extra":     strings.TrimSuffix(body, "}") + `,"text":"private-text"}`,
				"duplicate": `{"channel":"other",` + body[1:],
				"case":      strings.Replace(body, `"channel"`, `"Channel"`, 1),
				"nested":    strings.Replace(body, `"`+valueTestChannel+`"`, `{"key":"private-text"}`, 1),
				"nonstring": strings.Replace(body, `"`+valueTestChannel+`"`, "null", 1),
				"second":    body + "{}",
				"oversize":  strings.Repeat(" ", 2048) + body,
				"null":      "null",
			} {
				t.Run(name, func(t *testing.T) {
					valueResponse(t, m, valuePost(m, endpoint, bad), 400, key)
				})
			}
		})
	}
	var n int
	if err := m.history.db.QueryRow("SELECT count(*) FROM value_ratings").Scan(&n); err != nil || n != 0 {
		t.Fatal("rejected requests changed ratings", n, err)
	}
}

func TestValueAgentFeedbackScope(t *testing.T) {
	m, key := valueAccessFixture(t)
	h := m.history
	other := strings.Repeat("b2", 32)
	active := sampleCall(valueTestChannel, "active", time.Now().UTC(), nil)
	active[0].taskHash = taskDigest(other)
	h.flush(active)
	vote := func(body string, status int) {
		t.Helper()
		got := valueResponse(t, m, valuePost(m, "feedback", body), status, key)
		if status == 200 && (len(got) != 1 || got["accepted"] != true) {
			t.Fatal("unexpected feedback acknowledgment")
		}
	}
	summary := func(status int) object {
		t.Helper()
		got := valueResponse(t, m, valuePost(m, "summary", `{"channel":"`+valueTestChannel+`"}`), status, key)
		if status != 200 {
			return nil
		}
		return got["total"].(object)
	}
	for _, bad := range []string{key[:63], strings.ToUpper(key), strings.Repeat("z", 64)} {
		vote(valueVote(bad, "helped"), 400)
	}
	vote(valueVote(key, "private-text"), 400)
	vote(valueVote(other, "helped"), 404) // Only an unfinished call.
	vote(valueVote(strings.Repeat("c3", 32), "helped"), 404)
	vote(valueVote(taskDigest(key), "helped"), 404)
	vote(strings.Replace(valueVote(key, "helped"), "execute_query", "get_metadata", 1), 404)
	vote(strings.Replace(valueVote(key, "helped"), valueTestChannel, valueTestBinding, 1), 404)
	if summary(200)["rated_tasks"] != float64(0) {
		t.Fatal("unmatched feedback accepted")
	}
	for _, rating := range []string{"helped", "helped", "workaround"} {
		vote(valueVote(key, rating), 200)
		got := summary(200)
		if got["rated_tasks"] != float64(1) || got[rating] != float64(1) {
			t.Fatal("missing or duplicated rating")
		}
	}
	vote(valueVote(other, "missing"), 404)
	for _, scope := range []map[string]channelInfo{{}, {valueTestChannel: {obsolete: true, historyKey: valueTestBinding}}} {
		h.extra.Store(&scope)
		vote(valueVote(key, "missing"), 404)
		summary(404)
	}
	changed := map[string]channelInfo{valueTestChannel: {historyKey: "dvc:private-new"}}
	h.extra.Store(&changed)
	vote(valueVote(key, "missing"), 404)
	if summary(200)["calls"] != float64(0) {
		t.Fatal("old calls exposed under a reused channel name")
	}
	linked := map[string]channelInfo{valueTestChannel: {linkedKey: valueTestBinding}}
	h.extra.Store(&linked)
	got := summary(200)
	if got["workaround"] != float64(1) || got["helped"] != float64(0) || got["missing"] != float64(0) {
		t.Fatal("replacement or isolation failed")
	}
	vote(valueVote(key, "missing"), 200)
	var n int
	if err := h.db.QueryRow(`SELECT count(*) FROM value_ratings WHERE task=? AND channel=? AND tool='execute_query' AND rating='missing'`,
		taskDigest(key), valueTestBinding).Scan(&n); err != nil || n != 1 {
		t.Fatal("rating lost its binding", n, err)
	}
	if err := h.db.QueryRow("SELECT count(*) FROM value_ratings").Scan(&n); err != nil || n != 1 {
		t.Fatal("unexpected extra rating", n, err)
	}
}

func TestValueAgentMetadata(t *testing.T) {
	m, key := valueAccessFixture(t)
	// Capture events before the SQLite writer so that the privacy check
	// also covers the boundary between the MCP handler and the monitor.
	h := &callHistory{db: m.history.db, scope: m.channels, events: make(chan callEvent, 32)}
	m.history = h
	l := newLane(valueTestChannel)
	l.monitor = m
	client := catalogClient(t, toolServer(l, nil, nil, nil))
	for _, enabled := range []bool{false, true} {
		m.usePassword = enabled
		reply, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_channel_status", Arguments: object{},
			Meta: mcp.Meta{taskMetaKey: key, "other": "private-text"}})
		if err != nil || reply.IsError {
			t.Fatal("status call failed", err)
		}
		var events []callEvent
		var id string
		for len(h.events) > 0 {
			e := <-h.events
			if e.Stage == "started" {
				id = e.ID
				if enabled && e.taskHash != taskDigest(key) || !enabled && e.taskHash != "" {
					t.Fatal("invalid task association on the history queue")
				}
			}
			events = append(events, e)
		}
		if id == "" {
			t.Fatal("missing start event")
		}
		if err := h.write(events); err != nil {
			t.Fatal(err)
		}
		var raw, stored string
		if err := h.db.QueryRow(`SELECT c.record,coalesce(v.task,'') FROM calls c LEFT JOIN value_calls v ON v.call_id=c.id WHERE c.id=?`, id).Scan(&raw, &stored); err != nil {
			t.Fatal(err)
		}
		if enabled && stored != taskDigest(key) || !enabled && stored != "" {
			t.Fatal("invalid task association in SQLite")
		}
		for _, private := range []string{key, taskDigest(key), "private-text", taskMetaKey} {
			if strings.Contains(raw, private) {
				t.Fatal("task metadata copied into the call card")
			}
		}
	}
	valueResponse(t, m, valuePost(m, "summary", "{}"), 200, key)
}
