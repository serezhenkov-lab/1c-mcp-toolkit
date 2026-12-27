package main

import (
	"net/url"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestDailyLateFileOperationAfterRestart(t *testing.T) {
	for _, card := range []string{"retained", "retired"} {
		t.Run(card, func(t *testing.T) {
			root, l, j := localFixture(t)
			path := filepath.Join(root, "calls.sqlite3")
			scope := map[string]channelInfo{l.name: {Connection: "file"}}
			h := openHistory(path, scope, defaultLimits)
			defer func() { h.close() }()
			l.monitor = &proxyMonitor{history: h, channels: scope}
			id, created, err := j.reserve(l, lookupArgs{RequestID: "once", Code: "test", ExecutionContext: "server"}, "", nil)
			if err != nil || !created {
				t.Fatal(created, err)
			}
			cmd := fileJob("execute_code")
			cmd.id, cmd.journal = id, j
			cmd.trace = &callTrace{id: uuid.NewString(), channel: l.name, h: h}
			cmd.trace.event(callEvent{Stage: "started", Tool: "execute_code_operation"})
			wait := sendLocal(t, l, cmd, false)
			markClaim(t, l, id)

			// No MCP return was recorded before restart. Only the file
			// dispatch knows that the job is a tracked operation.
			h.close()
			h = openHistory(path, scope, defaultLimits)
			l.monitor.history = h
			if dailyStats(t, h)["totals"].(totals).Unknown != 1 {
				t.Fatal("missing interrupted call")
			}
			if card == "retired" {
				if _, err = h.db.Exec("DELETE FROM calls WHERE id=?", cmd.trace.id); err != nil {
					t.Fatal(err)
				}
			}
			respond(t, l.directory, id, true)
			if err = l.reconcile(root, j); err != nil {
				t.Fatal(err)
			}
			expect(t, wait, "success", true)
			h.close() // Drain the async receipt before reading its persisted contribution.
			h = openHistory(path, scope, defaultLimits)
			stored, err := j.snapshot(l.name, id)
			result, _ := stored["result"].(object)
			if err != nil || stored["status"] != "succeeded" || result["success"] != true {
				t.Fatal("operation result not stored", stored, err)
			}
			report := dailyStats(t, h)
			if sum := report["totals"].(totals); sum.Count != 1 || sum.Unknown != 1 || sum.Success != 0 {
				t.Fatalf("operation receipt replaced MCP outcome: %+v", sum)
			}
			if card == "retired" {
				if report["saved"] != 0 {
					t.Fatal("receipt recreated retired call")
				}
				var pending int
				if err = h.db.QueryRow("SELECT count(*) FROM daily_late WHERE waiting=1").Scan(&pending); err != nil || pending != 0 {
					t.Fatal("operation awaiting an impossible MCP correction", pending, err)
				}
				return
			}
			r := readMonitor(t, h, "call", url.Values{"id": {cmd.trace.id}})["call"].(callRecord)
			if r.Outcome != "unknown" || r.Operation != id || r.OperationState != "succeeded" || r.Receipt != "success" {
				t.Fatalf("wrong call or operation outcome: %+v", r)
			}
		})
	}
}
