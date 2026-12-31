package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

var rebindPeer = pluginTag{2, 6}

func rebindWire(t *testing.T, h *dvcHub, tag pluginTag) *dvcWire {
	t.Helper()
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer a.Close()
		h.serve(context.WithValue(t.Context(), pluginKey{}, tag), a)
	}()
	t.Cleanup(func() { b.Close(); <-done })
	return &dvcWire{pipe: b, lim: dvcMax}
}

func rebindStand(t *testing.T, root string, file bool) (*dvcHub, dvcHello, dvcHello) {
	t.Helper()
	reg, h := openUnifiedStand(t, root)
	m := reg.monitor
	m.host = "127.0.0.1"
	m.lookup = func(name string) *lane { h.router.Lock(); defer h.router.Unlock(); return h.lanes[name] }
	m.history = testHistory(t, m.channels)
	m.management = true
	old := testHello()
	if file {
		if _, why := reg.bind(old.Channel, old.DB, old.Instance, old.Attempt, true, time.Now()); why != "" {
			t.Fatal(why)
		}
		if why := reg.leave(old.Channel, old.Instance, old.Attempt, reg.receipt(old.Channel, old.Instance, old.Attempt), true); why != "released" {
			t.Fatal(why)
		}
	} else {
		w := localDVC(t, h)
		gen := boundDVC(t, h, w, old, nil)
		readyDVC(t, h, w, gen)
		sendDVC(t, w, dClose, object{"generation": gen})
		receiveDVC(t, w, dClosed)
		*old.Resume = true
	}
	fresh := testHello()
	fresh.Caps = append(slices.Clone(dvcCaps), rebindCap)
	fresh.DB = "v2:bsp:" + strings.Repeat("b", 64) + ":" + old.DB
	return h, old, fresh
}

func challengeFor(t *testing.T, h *dvcHub, fresh dvcHello, tag pluginTag) string {
	t.Helper()
	w := rebindWire(t, h, tag)
	sendDVC(t, w, dHello, fresh)
	reply := receiveDVC(t, w, dError)
	if reply["code"] != "access_denied" {
		t.Fatal(reply)
	}
	proof, _ := reply["rebind"].(string)
	return proof
}

func manageCandidate(t *testing.T, m *proxyMonitor, action, name, token string, want int) string {
	t.Helper()
	b, _ := json.Marshal(object{"channel": name, "confirmation": token, "data_verified": token != "" && action == "rebind"})
	req := httptest.NewRequest("POST", "http://"+m.host+"/ui/"+action, bytes.NewReader(b))
	req.Header.Set("Origin", "http://"+m.host)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("%s: got %d expected %d (%s)", action, rec.Code, want, rec.Body.String())
	}
	var reply object
	_ = json.Unmarshal(rec.Body.Bytes(), &reply)
	if token != "" || want != 200 {
		return ""
	}
	out, _ := reply["confirmation"].(string)
	if out == "" {
		t.Fatal("no token")
	}
	return out
}

func TestRebindConfirmation(t *testing.T) {
	for _, file := range []bool{false, true} {
		h, old, fresh := rebindStand(t, t.TempDir(), file)
		m := h.monitor
		preview := func(want int) string { return manageCandidate(t, m, "rebind", fresh.Channel, "", want) }
		legacy := fresh
		legacy.Caps = dvcCaps
		if challengeFor(t, h, legacy, rebindPeer) != "" || challengeFor(t, h, fresh, pluginTag{}) != "" {
			t.Fatal("unverified peer")
		}
		preview(409)
		proof := challengeFor(t, h, fresh, rebindPeer)
		if !dvcUUID(proof) {
			t.Fatal("no challenge")
		}
		m.management = false
		preview(403)
		m.management = true
		m.usePassword = true
		m.password = parseMonitorPassword(hashMonitorPassword([]byte("fixture")))
		preview(403)
		bad := httptest.NewRequest("POST", "http://"+m.host+"/ui/rebind", strings.NewReader("{}"))
		bad.Header.Set("Origin", "http://"+m.host)
		bad.Header.Set("Content-Type", "application/json")
		bad.Header.Set("Authorization", "Bearer expired")
		wr := httptest.NewRecorder()
		m.ServeHTTP(wr, bad)
		if wr.Code != 401 {
			t.Fatal("expired session admitted")
		}
		m.usePassword = false
		for _, method := range []string{"GET", "POST"} {
			req := httptest.NewRequest(method, "http://"+m.host+"/ui/rebind", strings.NewReader("{}"))
			req.Header.Set("Origin", "http://foreign")
			rec := httptest.NewRecorder()
			m.ServeHTTP(rec, req)
			if rec.Code != 403 {
				t.Fatal("foreign origin")
			}
		}
		prev := preview(200)
		fresh.Attempt = uuid.NewString()
		if next := challengeFor(t, h, fresh, rebindPeer); !dvcUUID(next) || next == proof {
			t.Fatal("challenge reused")
		}
		manageCandidate(t, m, "rebind", fresh.Channel, prev, 409)
		now := preview(200)
		manageCandidate(t, m, "rebind", fresh.Channel, now, 200)
		manageCandidate(t, m, "rebind", fresh.Channel, now, 409)
		cancel := manageCandidate(t, m, "cancel-rebind", fresh.Channel, "", 200)
		manageCandidate(t, m, "cancel-rebind", fresh.Channel, cancel, 200)
		preview(409)
		if file && h.registry.bindings[old.Channel].database != old.DB || !file && h.routes[old.Channel].binding != old.Binding {
			t.Fatal("changed without form proof")
		}
	}
}

func TestRebindBrowser(t *testing.T) {
	if os.Getenv("DVC_MONITOR_BROWSER") != "1" {
		t.Skip("DVC_MONITOR_BROWSER")
	}
	h, _, fresh := rebindStand(t, t.TempDir(), true)
	if !dvcUUID(challengeFor(t, h, fresh, rebindPeer)) {
		t.Fatal("missing candidate")
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(h.monitor.ServeHTTP))
	h.monitor.host = srv.Listener.Addr().String()
	srv.Start()
	defer srv.Close()
	out, err := exec.CommandContext(t.Context(), "node", "verify_rebind.cjs", srv.URL).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
