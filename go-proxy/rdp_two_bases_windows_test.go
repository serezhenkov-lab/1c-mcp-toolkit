package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Both forms use one simulated mstsc connection. The agent owns its own DVC.
func TestConfirmedAgentTwoBases(t *testing.T) {
	rig, _, _ := confirmedRig(t)
	h := testDVCHub(t)
	rig.h.dvc = h
	term := rig.h.terminals["lab"]
	session, disconnect := rig.connect(t, 51)
	defer disconnect()
	checkAgent := func() {
		t.Helper()
		v := term.invoke(t.Context(), "workspace_status", rdpInput(object{"session": session}))
		if v["success"] != true {
			t.Fatal("agent lost its session")
		}
	}
	checkAgent()
	type form struct {
		w          *dvcWire
		generation string
		route      *dvcRoute
	}
	open := func(name, db string) form {
		t.Helper()
		m := testHello()
		m.Channel, m.DB = name, strings.Repeat(db, 64)
		w := taggedDVC(t, h, pluginTag{51})
		gen := boundDVC(t, h, w, m, nil)
		readyDVC(t, h, w, gen)
		return form{w, gen, h.routes[name]}
	}
	closeForm := func(f form) {
		t.Helper()
		f.route.mu.Lock()
		stopped := f.route.active.stopped
		f.route.mu.Unlock()
		f.w.pipe.Close()
		<-stopped
		if f.route.invoke(t.Context(), "get_channel_status", object{})["session_count"] != 0 {
			t.Fatal("form still active")
		}
		checkAgent()
	}
	read := func(f form, value string) {
		t.Helper()
		done := make(chan object, 1)
		go func() {
			done <- f.route.invokeOn(t.Context(), "execute_query", object{"query": "ВЫБРАТЬ " + value + " КАК Ответ"}, f.generation)
		}()
		req := receiveDVC(t, f.w, dRequest)
		if !strings.Contains(string(rdpInput(req)), "ВЫБРАТЬ "+value+" КАК Ответ") {
			t.Fatal("wrong form")
		}
		resultDVC(t, f.w, f.generation, req, value)
		readyDVC(t, h, f.w, f.generation)
		if out := <-done; out["success"] != true || !strings.Contains(string(rdpInput(out)), `"Ответ":"`+value+`"`) {
			t.Fatal("wrong result")
		}
	}
	a, b := open("test-a", "a"), open("test-b", "b")
	if a.route.token == b.route.token || a.route.db == b.route.db || a.generation == b.generation {
		t.Fatal("shared database binding")
	}
	// Exercise the MCP boundary before and after the owner authorizes each
	// channel. A rejected read must never reach either form.
	const query = "ВЫБРАТЬ 42 КАК Ответ"
	connector := channelConnector{protected: h, local: http.NotFoundHandler()}
	for _, pair := range [][2]form{{a, b}, {b, a}} {
		f, other := pair[0], pair[1]
		for _, token := range []string{"", term.peer.Token, other.route.token} {
			body := rdpInput(object{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": object{"name": "execute_query", "arguments": object{"query": query}}})
			req := httptest.NewRequest(http.MethodPost, "/mcp?channel="+f.route.name, strings.NewReader(string(body)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			connector.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatal("unauthorized query", f.route.name, rec.Code)
			}
		}
		for _, peer := range []form{f, other} {
			nonce := uuid.NewString()
			sendDVC(t, peer.w, dPing, object{"generation": peer.generation, "nonce": nonce})
			if receiveDVC(t, peer.w, dPong)["nonce"] != nonce {
				t.Fatal("unexpected traffic before authorization")
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		client := formReadClient(t, ctx, f.route, false)
		done := make(chan error, 1)
		var result *mcp.CallToolResult
		go func() {
			var err error
			result, err = client.CallTool(ctx, &mcp.CallToolParams{Name: "execute_query", Arguments: object{"query": query}})
			done <- err
		}()
		req := receiveDVC(t, f.w, dRequest)
		if req["origin"] != f.generation || !strings.Contains(string(rdpInput(req)), query) {
			t.Fatal("wrong authorized channel", f.route.name)
		}
		resultDVC(t, f.w, f.generation, req, "42")
		readyDVC(t, h, f.w, f.generation)
		if err := <-done; err != nil || result == nil || result.IsError {
			t.Fatal("authorized query failed", f.route.name, err)
		}
		envelope, _ := result.StructuredContent.(object)
		response, _ := envelope["result"].(object)
		rows, _ := response["data"].([]any)
		if response["success"] != true || len(rows) != 1 {
			t.Fatal("expected one row", f.route.name)
		}
		row, _ := rows[0].(object)
		if row["Ответ"] != "42" {
			t.Fatal("wrong answer", f.route.name)
		}
		checkAgent()
	}
	read(b, "43")
	closeForm(a)
	read(b, "44")
	closeForm(b)
}
