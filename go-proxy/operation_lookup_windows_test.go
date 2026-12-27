package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const requestLookupName = "get_operation_by_request_id"

func TestOperationLookupLocal(t *testing.T) {
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"http", "file"} {
		t.Run(mode, func(t *testing.T) {
			var l *lane
			var j *journal
			if mode == "file" {
				l, j = dispatchFixture(t, t.TempDir())
				l.fileChannel = true
			} else {
				l, j = newLane("alpha"), admissionJournal(t)
				l.legacy()
			}
			client := catalogClient(t, toolServer(l, j, defs, nil))
			list, err := client.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			var tool *mcp.Tool
			for _, item := range list.Tools {
				if item.Name == requestLookupName {
					tool = item
				}
			}
			if tool == nil || !reflect.DeepEqual(tool.OutputSchema, catalogObject(t, defs["get_operation"].OutputSchema)) {
				t.Fatal("missing request lookup or wrong receipt schema")
			}
			schema := catalogObject(t, tool.InputSchema)
			keySchema := catalogObject(t, defs["execute_code_operation"].ValidationSchema.Properties["request_id"])
			if !reflect.DeepEqual(schema["properties"], object{"request_id": keySchema}) ||
				!reflect.DeepEqual(schema["required"], []any{"request_id"}) || schema["additionalProperties"] != false {
				t.Fatal(schema)
			}
			key := strings.Repeat("я", 128)
			id, created, err := j.reserve(l, lookupArgs{RequestID: key, Code: "test", ExecutionContext: "server"}, "", nil)
			if err != nil || !created {
				t.Fatal(err)
			}
			if err := j.running(id); err != nil {
				t.Fatal(err)
			}
			get := func() object {
				return catalogCall(t, client, requestLookupName, object{"request_id": key})
			}
			if out := get(); out["status"] != "running" || out["operation_id"] != id {
				t.Fatal(out)
			}
			if err := j.finish(id, object{"success": true, "data": "ok"}); err != nil {
				t.Fatal(err)
			}
			reference := catalogCall(t, client, "get_operation", object{"operation_id": id})
			if out := get(); !reflect.DeepEqual(out, reference) || out["result_available"] != true {
				t.Fatal(out)
			}
			other := catalogClient(t, toolServer(newLane("other"), j, defs, nil))
			if out := catalogCall(t, other, requestLookupName, object{"request_id": key}); out["error"] != "operation_not_found" || out["result"] != nil {
				t.Fatal("cross-channel lookup", out)
			}
			for _, args := range []object{{}, {"request_id": 3}, {"request_id": ""}, {"request_id": key + "я"}, {"request_id": key, "code": "ignored"}} {
				want := "invalid_request_id"
				if len(args) > 1 {
					want = "invalid_params"
				}
				if out := catalogCall(t, client, requestLookupName, args); out["error"] != want || out["operation_id"] != nil {
					t.Fatal(args, out)
				}
			}
			if _, err = j.db.Exec("UPDATE operations SET expires=1; PRAGMA query_only=ON"); err != nil {
				t.Fatal(err)
			}
			if out := get(); out["status"] != "result_expired" || out["operation_id"] != id || out["result"] != nil || out["result_available"] != false {
				t.Fatal(out)
			}
			dispatchCount(t, j, "SELECT count(*) FROM operations", 1)
			dispatchCount(t, j, "SELECT count(*) FROM http_delivery", 0)
			dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)
			if l.fileChannel {
				if files, err := filepath.Glob(filepath.Join(l.directory, "*.request.json")); err != nil || len(files) != 0 {
					t.Fatal("unexpected file dispatch", files, err)
				}
			}
			if len(l.slot) != 0 || l.status()["queued_count"] != 0 || l.retryLookup.Load() {
				t.Fatal("status lookup entered admission")
			}
			l.mutex.Lock()
			l.host = &hostOwner{tools: hostTools}
			l.mutex.Unlock()
			if out := get(); out["error"] != "tool_unavailable" || out["operation_id"] != nil {
				t.Fatal("server-only executor exposed a form operation", out)
			}
			l.mutex.Lock()
			l.host, l.parked = nil, true
			l.mutex.Unlock()
			if out := get(); out["error"] != "consumer_changed" || out["operation_id"] != nil {
				t.Fatal("stale route exposed a form operation", out)
			}
		})
	}
}

func TestOperationLookupProtectedHandoff(t *testing.T) {
	for _, mode := range []string{"http", "file"} {
		t.Run(mode, func(t *testing.T) {
			reg, h := openUnifiedStand(t, t.TempDir())
			m := testHello()
			m.Tools = append(m.Tools, "execute_code")
			w := localDVC(t, h)
			gen := boundDVC(t, h, w, m, nil)
			readyDVC(t, h, w, gen)
			r := h.routes[m.Channel]
			const key = "from-dvc"
			start := r.invoke(t.Context(), "execute_code_operation", object{"code": "Результат = 42;", "request_id": key, "wait_timeout_ms": json.Number("0")})
			req := receiveDVC(t, w, dRequest)
			id := req["operation_id"]
			if id == nil || id != start["operation_id"] {
				t.Fatal(start)
			}
			event := keyDVC(req)
			event["generation"], event["state"] = gen, "running"
			sendDVC(t, w, dState, event)
			resultDVC(t, w, gen, req, "ok")
			readyDVC(t, h, w, gen)
			sendDVC(t, w, dClose, object{"generation": gen})
			receiveDVC(t, w, dClosed)
			if _, why := reg.bind(m.Channel, m.DB, m.Instance, uuid.NewString(), mode == "file", time.Now()); why != "" {
				t.Fatal(why)
			}
			l := reg.lanes[m.Channel]
			anonymous := catalogClient(t, toolServer(l, reg.j, h.index, nil))
			args := object{"request_id": key}
			if out := catalogCall(t, anonymous, requestLookupName, args); out["error"] != "operation_not_found" || out["operation_id"] != nil {
				t.Fatal("anonymous access", out)
			}
			foreign := &dvcRoute{h: h, name: r.name, db: r.db, principal: r.principal, binding: uuid.NewString()}
			if out, err := lookupByRequestID(t.Context(), r.name, reg.j, foreign, args); err != nil || out["error"] != "operation_not_found" || out["result"] != nil {
				t.Fatal("foreign binding", out, err)
			}
			backend := httptest.NewServer(channelConnector{registry: reg, protected: h, local: http.NotFoundHandler()})
			defer backend.Close()
			for _, protocol := range []string{"stream", "sse"} {
				t.Run(protocol, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					url := backend.URL + "/mcp?channel=" + m.Channel
					hc := &http.Client{Transport: dvcAuth{r.token}}
					var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: url, HTTPClient: hc}
					if protocol == "sse" {
						tr = &mcp.SSEClientTransport{Endpoint: url, HTTPClient: hc}
					}
					client := mcp.NewClient(&mcp.Implementation{Name: "lookup", Version: "1"}, nil)
					session, err := client.Connect(ctx, tr, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer session.Close()
					reference := catalogCall(t, session, "get_operation", object{"operation_id": id})
					for i := 0; i < 2; i++ {
						out := catalogCall(t, session, requestLookupName, args)
						if !reflect.DeepEqual(out, reference) || out["operation_id"] != id || out["status"] != "succeeded" || out["result_available"] != true {
							t.Fatal(out)
						}
					}
				})
			}
			if _, err := h.j.db.Exec("UPDATE operations SET expires=1"); err != nil {
				t.Fatal(err)
			}
			if out, err := lookupByRequestID(t.Context(), r.name, reg.j, r, args); err != nil || out["status"] != "result_expired" || out["result"] != nil || out["operation_id"] != id {
				t.Fatal(out, err)
			}
			dispatchCount(t, reg.j, "SELECT count(*) FROM operations", 0)
			dispatchCount(t, reg.j, "SELECT count(*) FROM file_dispatch", 0)
			dispatchCount(t, reg.j, "SELECT count(*) FROM http_delivery", 0)
			dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 1)
			// Emulate two conflicting journals restored from legacy backups.
			if _, err := reg.j.db.Exec(`INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated)
				VALUES(?,?,?,'legacy','execute_code','unknown',1,1)`, uuid.NewString(), r.name, key); err != nil {
				t.Fatal(err)
			}
			if out, err := lookupByRequestID(t.Context(), r.name, reg.j, r, args); err != nil || out["error"] != "request_conflict" || out["operation_id"] != nil {
				t.Fatal(out, err)
			}
			if out := r.invoke(t.Context(), requestLookupName, args); out["error"] != "request_conflict" || out["operation_id"] != nil {
				t.Fatal("ambiguous request on DVC", out)
			}
			// Reused channel name with a different database. The colliding
			// local record must neither be returned nor cause a conflict.
			if _, err := reg.j.db.Exec("UPDATE channel_binding SET database_id=? WHERE name=?", strings.Repeat("c", 64), r.name); err != nil {
				t.Fatal(err)
			}
			if out := r.invoke(t.Context(), requestLookupName, args); out["operation_id"] != id || out["status"] != "result_expired" {
				t.Fatal("unrelated local journal affected DVC lookup", out)
			}
			// Hold the only protected SQL connection. A missing link must
			// reject the lookup without consulting this other journal.
			conn, err := h.j.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if out, err := lookupByRequestID(ctx, r.name, reg.j, r, args); err != nil || out["error"] != "operation_not_found" || out["operation_id"] != nil {
				t.Fatal("lookup crossed a disconnected binding", out, err)
			}
			if out, err := lookupByRequestID(ctx, r.name, reg.j, nil, args); err != nil || out["status"] != "unknown" || out["operation_id"] == id {
				t.Fatal("anonymous lookup used protected journal", out, err)
			}
		})
	}
}

func TestOperationLookupUnavailable(t *testing.T) {
	j := admissionJournal(t)
	args := object{"request_id": "absent"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := lookupByRequestID(ctx, "test", j, nil, args); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := j.db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, store := range []*journal{nil, j} {
		if out, err := lookupByRequestID(t.Context(), "test", store, nil, args); err != nil || out["error"] != "operation_store_unavailable" {
			t.Fatal(out, err)
		}
	}
	// An unreadable endpoint table cannot prove that a second matching
	// operation does not exist. Do not silently fall back to either journal.
	reg, h := openUnifiedStand(t, t.TempDir())
	r := &dvcRoute{h: h, name: "test", binding: uuid.NewString()}
	if err := reg.j.db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, local := range []*journal{nil, reg.j} {
		if out, err := lookupByRequestID(t.Context(), r.name, local, r, args); err != nil || out["error"] != "operation_store_unavailable" {
			t.Fatal(out, err)
		}
	}
}
