package main

import (
	"context"
	"encoding/json"
	"net"
	"sync/atomic"
	"testing"

	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpterminal"
)

// Lose the reply after applying an action. A wrong receipt must not release
// the reservation or permit another dispatch on the replacement connection.
func TestAgentFormLostReply(t *testing.T) {
	dev := rdplink.Access{Mode: "development", Isolated: true}
	for _, method := range []string{"select_test_item", "fill_test_field"} {
		t.Run(method, func(t *testing.T) {
			rights := []string{method}
			r := mockAccess(t, rights, rights, dev, dev)
			term := r.h.terminals["lab"]
			id, launch := formID(), formID()
			target, expected := rdpterminal.FormBinding(method)
			var calls atomic.Int32
			var proof atomic.Bool
			r.serve = func(ctx context.Context, c net.Conn, p *rdplink.Peer) error {
				caps := dev.Handshake([]string{"status", "task_status", method}, false)
				return rdplink.Serve(ctx, c, caps, func() string { return "online" }, func(ctx context.Context, m string, b json.RawMessage) (json.RawMessage, error) {
					switch m {
					case method:
						calls.Add(1)
						c.Close()
						return nil, rdplink.ErrDenied
					case "task_status":
						var key string
						if json.Unmarshal(b, &key) != nil || key != id {
							return nil, rdplink.ErrDenied
						}
						if !proof.Load() {
							key = launch
						}
						return json.Marshal(rdpterminal.Report{Operation: rdpops.Operation{ID: key, Kind: method, State: rdpops.Succeeded}})
					}
					return nil, rdplink.ErrDenied
				})
			}
			sid, stop := r.connect(t, 11)
			run := func(want string) {
				t.Helper()
				o := term.invoke(t.Context(), method, rdpInput(object{"session": sid, "request_id": id, "launch_id": launch, "target": target, "expected": expected}))
				if o["state"] != want || (o["verified"] == true) != (want == "succeeded") || calls.Load() != 1 {
					t.Fatal(want, o, calls.Load())
				}
			}
			run("unknown")
			stop()
			sid, _ = r.connect(t, 12)
			run("unknown")
			proof.Store(true)
			run("succeeded")
			run("succeeded")
		})
	}
}
