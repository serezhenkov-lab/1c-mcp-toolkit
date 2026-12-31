package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"toolkit-proxy/internal/rdpfiles"
	"toolkit-proxy/internal/rdplink"
)

func TestPairOwner(t *testing.T) {
	h := pairTestHub(t)
	m := terminalFixture(t, false, false)
	m.connectAgents(h)
	var pid uint32 = 17
	m.pairOwner.owner = func(*http.Request) uint32 { return pid }
	m.pairOwner.approve = func(label string) bool { return label == "a1324bbc" }
	sendRequest := func(action, token, origin string, want int) string {
		req := httptest.NewRequest("POST", "http://"+m.host+"/ui/pair", strings.NewReader(action))
		req.Header.Set("Origin", origin)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Toolkit-Action", "pair")
		req.Header.Set("X-Toolkit-Owner", token)
		w := httptest.NewRecorder()
		m.ServeHTTP(w, req)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("http %d, want %d", w.Code, want)
		}
		return w.Body.String()
	}
	const openReq = `{"Action":"open","Label":"a1324bbc"}`
	const listReq = `{"Action":"list"}`
	origin := "http://" + m.host
	sendRequest(listReq, "", origin, 403)
	sendRequest(openReq, "", "http://remote.invalid", 403)
	pid = 0
	sendRequest(openReq, "", origin, 403)
	pid = 17
	var s struct{ Owner string }
	if json.Unmarshal([]byte(sendRequest(openReq, "", origin, 200)), &s) != nil || s.Owner == "" {
		t.Fatal("owner")
	}
	pid = 12
	sendRequest(listReq, s.Owner, origin, 403)
	pid = 17
	sendRequest(listReq, s.Owner, origin, 200)
	sendRequest(listReq, s.Owner, "", 403)
	sendRequest(`{"Action":"revoke","Name":"lab"}`, s.Owner, origin, 403)
	sendRequest(`{"Action":"pair","Name":"lab","Code":"000001","ID":"expired"}`, s.Owner, origin, 410)
	m.pairOwner.until = time.Now()
	sendRequest(listReq, s.Owner, origin, 403)
	m.usePassword = true
	sendRequest(openReq, "", origin, 403)
	m.agentHub = nil
	sendRequest(listReq, s.Owner, origin, 403)
}

func TestPairProcessOwner(t *testing.T) {
	if os.Getenv("TOOLKIT_AGENT_BROWSER") != "1" {
		t.Skip("requires an interactive Windows profile with permission to query local TCP owners")
	}
	done := make(chan uint32, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { done <- localBrowser(r) }))
	defer srv.Close()
	client := http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	res, e := client.Get(srv.URL)
	if e != nil {
		t.Fatal(e)
	}
	res.Body.Close()
	if got := <-done; got != uint32(os.Getpid()) {
		t.Fatal("unexpected local PID", got)
	}
}

func TestPairBrowser(t *testing.T) {
	if os.Getenv("TOOLKIT_AGENT_BROWSER") != "1" {
		t.Skip("requires Playwright")
	}
	h := pairTestHub(t)
	term := pairTestTerminal(t)
	inv, _ := rdplink.NewInvitation()
	label, code := inv.Display()
	wrong := "000000"
	if wrong == code {
		wrong = "111111"
	}
	m := terminalFixture(t, false, false)
	m.connectAgents(h)
	m.pairOwner.approve = func(string) bool { return true } // no native dialog on the test desktop
	srv := httptest.NewUnstartedServer(m)
	m.host = srv.Listener.Addr().String()
	srv.Start()
	defer srv.Close()
	raw, client := net.Pipe()
	defer raw.Close()
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	go func() { defer raw.Close(); splitDVC(ctx, raw, pluginTag{1}, h.accept) }()
	linked := make(chan error, 1)
	go func() {
		ch, e := term.OpenPair(ctx, client, inv, false)
		if e == nil {
			e = ch.Invite(ctx, inv, func(name string, der []byte) error {
				if name != "stand" || !bytes.Equal(der, h.profile.DER()) {
					return rdplink.ErrDenied
				}
				return nil
			})
		}
		linked <- e
	}()
	for len(h.invites.list()) == 0 {
		if ctx.Err() != nil {
			t.Fatal("no invitation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	noAgent := terminalFixture(t, false, false)
	other := httptest.NewUnstartedServer(noAgent)
	noAgent.host = other.Listener.Addr().String()
	other.Start()
	defer other.Close()
	// With the listener disabled the web UI has no endpoint. Reserve the
	// address only for this test and stop it before starting the browser.
	off := httptest.NewServer(http.NotFoundHandler())
	off.Close()
	cmd := exec.CommandContext(ctx, "node", "verify_monitor_pair.cjs", srv.URL, other.URL, off.URL)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error("browser failed", err, strings.ReplaceAll(log.String(), code, "[redacted]"))
		}
	}()
	if err := json.NewEncoder(in).Encode([]string{label, wrong, code}); err != nil {
		t.Fatal(err)
	}
	signals := bufio.NewScanner(out)
	if !signals.Scan() || signals.Text() != "paired" {
		t.Fatal("browser did not confirm the new pair")
	}
	select {
	case err := <-linked:
		if err != nil || !h.paired("stand", term.DER()) {
			t.Fatal("pair confirmation", err)
		}
	case <-ctx.Done():
		t.Fatal("terminal did not confirm pairing")
	}
	checkFirstPairWork(t, ctx, h, term)
	if _, err := in.Write([]byte("checked\n")); err != nil {
		t.Fatal(err)
	}
	in.Close()
	if signals.Scan() || signals.Err() != nil || len(h.routes()) != 0 {
		t.Fatal("browser did not revoke the test pair")
	}
}

// TASK-125, 9.1. Use the browser's own pair and the default exchange folders.
// Only the two ends of the RDP virtual channel are connected in memory.
func checkFirstPairWork(t *testing.T, ctx context.Context, h *agentHub, p *rdplink.Profile) {
	t.Helper()
	r := openInvitedTerminal(t, h, p)
	session, disconnect := r.connectAs(t, 1, "stand")
	defer disconnect()
	term := h.routes()["stand"]
	roots := term.options().Roots
	call := func(method string, args object) object {
		t.Helper()
		args["session"] = session
		result := term.invoke(ctx, method, rdpInput(args))
		if result["success"] != true {
			t.Fatal(method, result["error"], result["reason"])
		}
		return result
	}
	wait := func(key, state string) {
		t.Helper()
		eventuallyAgent(t, func() bool {
			status := term.taskStatus(ctx, key, session)
			if status["state"] == state {
				return true
			}
			switch status["state"] {
			case "starting", "running":
				return false
			}
			t.Fatal(status["action"], status["state"], status["reason"], status["error"])
			return false
		})
	}
	const filename = "first.xml"
	data := []byte("<test>проверка</test>")
	if err := os.WriteFile(filepath.Join(roots.Send, filename), data, 0600); err != nil {
		t.Fatal(err)
	}
	key := rdpKey(t)
	call("upload", object{"request_id": key, "source": filename, "target": filename})
	wait(key, "succeeded")
	// The agent receives files in its inbox. Only its outbox can be downloaded.
	results, ok := call("find_files", object{})["data"].(rdpfiles.Matches)
	if !ok || len(results.Files) != 1 || results.Files[0].SHA != rdplink.Fingerprint(data) {
		t.Fatal("unexpected inbox after first upload")
	}
	key = rdpKey(t)
	call("copy_file", object{"request_id": key, "files": []rdpfiles.Selection{results.Files[0].Selection}, "target": "return.xml"})
	wait(key, "succeeded")
	key = rdpKey(t)
	call("download", object{"request_id": key, "source": "return.xml", "target": filename})
	wait(key, "succeeded")
	if back, err := os.ReadFile(filepath.Join(roots.Receive, filename)); err != nil || !bytes.Equal(back, data) {
		t.Fatal("first XML round trip failed", err)
	}
	key = rdpKey(t)
	call("run_task", object{"task": "demo_bat", "count": 3, "request_id": key})
	wait(key, "running")
	if strings.Count(string(rdpInput(call("list_processes", object{}))), key) != 1 {
		t.Fatal("expected exactly one launch of the report")
	}
	wait(key, "succeeded")
	if bytes.Contains(rdpInput(call("list_processes", object{})), []byte(key)) {
		t.Fatal("completed report still listed")
	}
}
