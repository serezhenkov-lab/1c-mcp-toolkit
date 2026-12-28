package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"math/rand"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpshot"
)

func TestAgentScreenshotUnknownLaunch(t *testing.T) {
	r := mockRDP(t, nil, nil)
	session, _ := r.connect(t, 1)
	launch, _ := uuid.NewV7()
	for _, mode := range []string{"window", "dialog"} {
		id, _ := uuid.NewV7()
		params, _ := json.Marshal(object{"name": "rdp_screenshot", "arguments": object{
			"session": session, "request_id": id.String(), "mode": mode, "launch_id": launch.String(),
		}})
		call := func() string {
			code, reply := r.rpc("/mcp/rdp?terminal=lab", r.h.terminals["lab"].peer.Token, "tools/call", string(params))
			if code != 200 || strings.Contains(reply, "image/png") {
				t.Fatal("unexpected response", code)
			}
			return reply
		}
		if !strings.Contains(call(), "launch_unavailable") || !strings.Contains(call(), "failed") {
			t.Fatal(mode, "expected missing launch and failed receipt")
		}
	}
}

func TestAgentScreenshot(t *testing.T) { screenshotViews(t) }
func screenshotViews(t *testing.T) []string {
	r := mockRDP(t, nil, nil)
	term := r.h.terminals["lab"]
	const path = "/mcp/rdp?terminal=lab"
	rpc := func(method string, args object) string {
		raw, _ := json.Marshal(args)
		code, b := r.rpc(path, term.peer.Token, method, string(raw))
		if code != 200 {
			t.Fatal("HTTP", code)
		}
		return b
	}
	call := func(args object) string {
		return rpc("tools/call", object{"name": "rdp_screenshot", "arguments": args})
	}
	img := image.NewRGBA(image.Rect(0, 0, 510, 420))
	rand.New(rand.NewSource(77)).Read(img.Pix)
	var buf bytes.Buffer
	if png.Encode(&buf, img) != nil {
		t.Fatal("fixture")
	}
	encoded := base64.StdEncoding.EncodeToString(buf.Bytes())
	var count atomic.Int32
	caps := []string{"status", "task_status"}
	r.serve = func(ctx context.Context, c net.Conn, p *rdplink.Peer) error {
		var stream rdpshot.Stream
		defer stream.Close()
		return rdplink.Serve(ctx, c, caps, func() string {
			if r.paused.Load() {
				return "paused"
			}
			return "online"
		}, func(ctx context.Context, m string, b json.RawMessage) (json.RawMessage, error) {
			var q rdpshot.Request
			if m != "screenshot" || rdplink.Decode(b, &q) != nil {
				return nil, rdplink.ErrDenied
			}
			return stream.Part(q, rdplink.FrameLimit(ctx), func() bool { return true }, func() ([]byte, string) { count.Add(1); return bytes.Clone(buf.Bytes()), "" })
		})
	}
	old, stop := r.connect(t, 1)
	if strings.Contains(rpc("tools/list", object{}), "rdp_screenshot") {
		t.Fatal("old agent")
	}
	stop()
	caps = append(caps, "screenshot")
	sid, disconnect := r.connect(t, 2)
	if !strings.Contains(rpc("tools/list", object{}), "rdp_screenshot") {
		t.Fatal("missing tool")
	}
	id, _ := uuid.NewV7()
	args := object{"session": sid, "request_id": id.String(), "mode": "desktop"}
	for _, invalid := range []object{{"mode": ""}, {"mode": "dialog"}, {"mode": "window"}, {"mode": "other"}, {"launch_id": id.String()}, {"session": old}, {"pid": 77}} {
		data := object{}
		for k, v := range args {
			data[k] = v
		}
		for k, v := range invalid {
			data[k] = v
		}
		if strings.Contains(call(data), "image/png") || count.Load() != 0 {
			t.Fatal("unsafe target")
		}
	}
	check := func(raw string) {
		if strings.Count(raw, encoded) != 1 || strings.Count(raw, "image/png") != 1 {
			t.Fatal("not a single MCP image", len(raw))
		}
		var result struct {
			Result struct {
				Content           []struct{ Type string }
				StructuredContent map[string]any
			}
		}
		if json.Unmarshal([]byte(raw), &result) != nil || len(result.Result.Content) != 1 || result.Result.Content[0].Type != "image" || result.Result.StructuredContent["success"] != true {
			t.Fatal("MCP schema")
		}
	}
	check(call(args))
	if raw := call(args); strings.Contains(raw, "image/png") || !strings.Contains(raw, "succeeded") {
		t.Fatal("replay")
	}
	if raw := rpc("tools/call", object{"name": "rdp_task_status", "arguments": object{"session": sid, "request_id": id.String()}}); strings.Contains(raw, "image/png") || !strings.Contains(raw, "succeeded") {
		t.Fatal("status")
	}
	if !strings.Contains(call(object{"session": sid, "mode": "window", "launch_id": id.String(), "request_id": id.String()}), "request_conflict") {
		t.Fatal("conflict")
	}
	m := terminalFixture(t, false, false)
	m.agents.names = []string{"lab"}
	m.connectAgents(r.h)
	next, _ := uuid.NewV7()
	args["request_id"] = next.String()
	check(call(args))
	history := terminalAPI(t, m, "terminals", 200)
	if !strings.Contains(history, "rdp_screenshot") || !strings.Contains(history, `"count":1`) || strings.Contains(history, encoded[:24]) || strings.Contains(history, sid) {
		t.Fatal("history")
	}
	card := terminalAPI(t, m, "channels?terminal=lab", 200)
	if !strings.Contains(card, "rdp_screenshot") || strings.Contains(card, encoded[:24]) || strings.Contains(card, sid) {
		t.Fatal("card")
	}
	if !strings.Contains(terminalAPI(t, m, "terminals?q=screenshot", 200), `"count":1`) {
		t.Fatal("search")
	}
	if count.Load() != 2 {
		t.Fatal("retake")
	}
	r.paused.Store(true)
	term.current(sid, "status").link.Call(t.Context(), "status", nil, false)
	if strings.Contains(rpc("tools/list", object{}), "rdp_screenshot") {
		t.Fatal("paused")
	}
	disconnect()
	r.paused.Store(false)
	fresh, _ := r.connect(t, 3)
	args["session"] = fresh
	if !strings.Contains(call(args), "request_conflict") || count.Load() != 2 {
		t.Fatal("generation")
	}
	if err := r.pc.Revoke("lab"); err != nil {
		t.Fatal(err)
	}
	if code, _ := r.rpc(path, term.peer.Token, "tools/call", fmt.Sprintf(`{"name":"rdp_screenshot","arguments":{"session":%q}}`, fresh)); code != 404 {
		t.Fatal("revoked")
	}
	terminalAPI(t, m, "terminals", 404)
	terminalAPI(t, m, "terminals?q=screenshot", 404)
	return []string{card, history}
}
