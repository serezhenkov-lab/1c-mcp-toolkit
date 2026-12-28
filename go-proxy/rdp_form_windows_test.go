package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpterminal"
)

func formID() string { return uuid.Must(uuid.NewV7()).String() }
func TestKeyboardDevOnly(t *testing.T) {
	dev := rdplink.Access{Mode: "development", Isolated: true}
	rights := []string{"list_1c", "ensure_toolkit", "type_test_digits"}
	if _, err := dev.Caps(rights); (err == nil) != rdpenv.Dev {
		t.Fatal("unexpected build access", err)
	}
	if _, err := dev.Caps(rights[2:]); err == nil {
		t.Fatal("keyboard without launch")
	}
	if !rdpenv.Dev {
		return
	}
	for _, mode := range []rdplink.Access{{Mode: "observe"}, {Mode: "standard"}} {
		caps, err := mode.Caps(rights)
		if err != nil || strings.Contains(strings.Join(caps, ","), "type_test_digits") {
			t.Fatal(caps, err)
		}
	}
	r := mockAccess(t, rights, rights, dev, dev)
	sid, _ := r.connect(t, 1)
	term := r.h.terminals["lab"]
	target, expected := rdpterminal.FormBinding("type_test_digits")
	q := object{"session": sid, "request_id": formID(), "launch_id": formID(), "target": target, "expected": expected}
	call := func() string {
		b, _ := json.Marshal(object{"name": "rdp_type_test_digits", "arguments": q})
		_, s := r.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/call", string(b))
		return s
	}
	q["text"] = "private_sample"
	if s := call(); strings.Contains(s, "private_sample") || strings.Contains(s, "launch_unavailable") {
		t.Fatal("unexpected text accepted or disclosed")
	}
	delete(q, "text")
	for i := 0; i < 2; i++ {
		if s := call(); !strings.Contains(s, "rejected") || !strings.Contains(s, "launch_unavailable") {
			t.Fatal(s)
		}
	}
}
func TestAgentFormIsolation(t *testing.T) {
	dev := rdplink.Access{Mode: "development", Isolated: true}
	rights := []string{"open_test_form", "select_test_item", "fill_test_field"}
	for _, pair := range [][2]rdplink.Access{{dev, {}}, {{}, dev}, {dev, {Mode: "observe"}}} {
		r := mockAccess(t, rights, rights, pair[0], pair[1])
		sid, stop := r.connect(t, 1)
		term := r.h.terminals["lab"]
		if !term.has("screenshot") || term.has("fill_test_field") || term.current(sid, "open_test_form") != nil {
			t.Fatal("snapshot privilege escalation")
		}
		stop()
	}
	formViews(t)
}
func formViews(t *testing.T) []string {
	dev := rdplink.Access{Mode: "development", Isolated: true}
	rights := []string{"open_test_form", "select_test_item", "fill_test_field"}
	r := mockAccess(t, rights, rights, dev, dev)
	term := r.h.terminals["lab"]
	sid, _ := r.connect(t, 2)
	m := terminalFixture(t, false, false)
	m.agents.names = []string{"lab"}
	m.connectAgents(r.h)
	call := func(method string, a object) string {
		b, _ := json.Marshal(object{"name": "rdp_" + method, "arguments": a})
		_, s := r.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/call", string(b))
		if strings.Contains(s, "private_sample") || strings.Contains(s, "TEST-114") {
			t.Fatal("input disclosed")
		}
		return s
	}
	for _, method := range rights[1:] {
		target, expected := rdpterminal.FormBinding(method)
		a := object{"session": sid, "request_id": formID(), "launch_id": formID(), "target": target, "expected": expected}
		for _, bad := range []object{{"target": "login.password"}, {"target": "confirm_save"}, {"target": "confirm_unsafe"}, {"expected": "private_sample"}, {"text": "private_sample"}, {"session": formID()}, {"pid": 1}} {
			q := object{}
			for k, v := range a {
				q[k] = v
			}
			for k, v := range bad {
				q[k] = v
			}
			if strings.Contains(call(method, q), "succeeded") {
				t.Fatal("accepted unsafe input")
			}
			if _, err := r.h.ledger.Get(term.peer.PairID(), a["request_id"].(string)); err != rdpops.ErrNotFound {
				t.Fatal("reserved invalid operation")
			}
		}
		raw := call(method, a)
		if !strings.Contains(raw, "rejected") || !strings.Contains(call(method, a), "rejected") {
			t.Fatal("unknown form", raw)
		}
		a["launch_id"] = formID()
		if !strings.Contains(call(method, a), "request_conflict") {
			t.Fatal("conflict")
		}
	}
	card := terminalAPI(t, m, "channels?terminal=lab", 200)
	log := terminalAPI(t, m, "terminals", 200)
	for _, bad := range []string{"TEST-114", "private_sample", "login.password", "test_form.choice", "test_form.note", "second_selected", "sample_present", "image/png", sid} {
		if strings.Contains(card+log, bad) {
			t.Fatal("monitor leaked input")
		}
	}
	if !strings.Contains(log, "rdp_fill_test_field") || !strings.Contains(log, "rdp_select_test_item") {
		t.Fatal("missing calls")
	}
	terminalAPI(t, m, "terminals?terminal=hidden-terminal", 404)
	if err := os.WriteFile(filepath.Join(r.term.Dir, "policy.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if term.accessNow(t.Context(), term.current(sid, "select_test_item"), "select_test_item") {
		t.Fatal("permission revocation")
	}
	return []string{card, log}
}
