package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpterminal"
)

type rdpRig struct {
	serve    func(context.Context, net.Conn, *rdplink.Peer) error
	h        *agentHub
	pc, term *rdplink.Profile
	svc      *rdpterminal.Service
	paused   atomic.Bool
	folder   string
}

func mockRDP(t *testing.T, pcAllow, termAllow []string) *rdpRig {
	t.Helper()
	return mockAccess(t, pcAllow, termAllow, rdplink.Access{}, rdplink.Access{})
}
func mockAccess(t *testing.T, pcAllow, termAllow []string, pcMode, terminalMode rdplink.Access, setup ...func(*rdpterminal.Policy)) *rdpRig {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("LOCALAPPDATA", dir)
	if p, e := rdplink.ProfileDir(true); e != nil || filepath.Dir(p) != dir {
		t.Fatal("requires isolated profile")
	}
	var rig rdpRig
	rig.folder = dir
	pc, e := rdplink.OpenProfile(true, true)
	if e != nil {
		t.Fatal(e)
	}
	terminal, e := rdplink.OpenProfile(false, true)
	if e != nil {
		t.Fatal(e)
	}
	rig.pc, rig.term = pc, terminal
	trust := func(a, b *rdplink.Profile, name string) {
		t.Helper()
		if e := a.Trust(name, base64.StdEncoding.EncodeToString(b.DER()), rdplink.Fingerprint(b.DER())); e != nil {
			t.Fatal(e)
		}
	}
	trust(pc, terminal, "lab")
	trust(terminal, pc, "pc")
	sub := func(n string) string {
		path := filepath.Join(dir, n)
		if e := os.Mkdir(path, 0700); e != nil {
			t.Fatal(e)
		}
		return path
	}
	termPolicy := rdpterminal.Policy{Access: terminalMode, Allow: termAllow, Roots: rdplink.Roots{Send: sub("out"), Receive: sub("in"), Logs: sub("logs")}}
	for _, configure := range setup {
		configure(&termPolicy)
	}
	raw, e := json.Marshal(termPolicy)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(terminal.Dir, "policy.json"), raw, 0600); e != nil {
		t.Fatal(e)
	}
	rig.svc, e = rdpterminal.Open(terminal, &rig.paused)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if rig.svc != nil {
			rig.svc.Close()
		}
	})
	rig.serve = rig.svc.Serve
	cfg := settings{RDP: true, AgentTerminals: map[string]agentOptions{"lab": {Access: pcMode, Allow: pcAllow, Roots: rdplink.Roots{Send: sub("send"), Receive: sub("receive")}}}}
	rig.h, e = agentsWithProfile(t.Context(), cfg, nil, pc)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(rig.h.close)
	return &rig
}

func eventuallyAgent(t *testing.T, condition func() bool) {
	t.Helper()
	end := time.Now().Add(10 * time.Second)
	for time.Now().Before(end) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("deadline waiting for local agent")
}
func (r *rdpRig) connect(t *testing.T, tag byte) (string, func()) {
	t.Helper()
	return r.connectAs(t, tag, "lab")
}
func (r *rdpRig) connectAs(t *testing.T, tag byte, name string) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	a, b := net.Pipe()
	server, client := make(chan struct{}), make(chan struct{})
	go func() { defer close(server); defer a.Close(); splitDVC(ctx, a, pluginTag{tag}, r.h.accept) }()
	p, e := r.term.Peer("pc")
	if e != nil {
		t.Fatal(e)
	}
	secure, e := r.term.ConnectTLS(ctx, b, p)
	if e != nil {
		t.Fatal(e)
	}
	go func() { defer close(client); defer b.Close(); _ = r.serve(ctx, secure, p) }()
	stop := func() { cancel(); a.Close(); b.Close(); <-server; <-client }
	t.Cleanup(stop)
	terminal := r.h.terminals[name]
	var id string
	eventuallyAgent(t, func() bool {
		terminal.mu.Lock()
		defer terminal.mu.Unlock()
		for k, l := range terminal.sessions {
			if l.tag[0] == tag {
				id = k
				return true
			}
		}
		return false
	})
	return id, stop
}

func (r *rdpRig) rpc(path, token, method, params string) (int, string) {
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:6004"+path, strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s","params":%s}`, method, params)))
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router := http.NewServeMux()
	router.Handle("/mcp/rdp", r.h)
	c := channelConnector{local: router}
	c.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func TestAgentEndpoint(t *testing.T) {
	r := mockRDP(t, []string{"list", "upload"}, []string{"list", "download"})
	path := "/mcp/rdp?terminal=lab"
	term := r.h.terminals["lab"]
	token := term.peer.Token
	for _, p := range []string{path + "&channel=default", path + "&terminal=lab", "/mcp/rdp", "/mcp/rdp?terminal=other"} {
		if code, _ := r.rpc(p, token, "tools/list", "{}"); code != 404 {
			t.Fatal("wrong endpoint accepted", code)
		}
	}
	if code, _ := r.rpc(path, "database_token", "tools/list", "{}"); code != 404 {
		t.Fatal("database key accepted")
	}
	code, b := r.rpc(path, token, "tools/list", "{}")
	if code != 200 || !strings.Contains(b, "rdp_status") || strings.Contains(b, "rdp_list_files") {
		t.Fatal("offline catalog", code, b)
	}
	old, stop := r.connect(t, 1)
	code, b = r.rpc(path, token, "tools/list", "{}")
	if code != 200 || !strings.Contains(b, "rdp_list_files") || strings.Contains(b, "rdp_download") || strings.Contains(b, "rdp_upload") || strings.Contains(b, "execute_code") {
		t.Fatal("catalog mismatch", b)
	}
	code, b = r.rpc(path, token, "tools/call", `{"name":"rdp_status","arguments":{}}`)
	if code != 200 || !strings.Contains(b, old) || strings.Contains(b, token) {
		t.Fatal("status mismatch", code)
	}
	code, b = r.rpc(path, token, "tools/call", fmt.Sprintf(`{"name":"rdp_list_files","arguments":{"session":"%s","root":"send"}}`, old))
	if code != 200 || !strings.Contains(b, `"success":true`) {
		t.Fatal("call mismatch", code, b)
	}
	id2, stop2 := r.connect(t, 2)
	defer stop2()
	if id2 == old || term.current("", "list") != nil || term.current(id2, "list") == term.current(old, "list") {
		t.Fatal("ambiguous session")
	}
	r.paused.Store(true)
	sess := term.current(old, "status")
	if sess == nil {
		t.Fatal("lost session")
	}
	sess.link.Call(t.Context(), "status", nil, false)
	if term.current(old, "list") != nil {
		t.Fatal("ignored pause")
	}
	r.paused.Store(false)
	stop()
	id3, _ := r.connect(t, 3)
	if id3 == old || term.current(old, "list") != nil || term.current(id3, "list") == nil {
		t.Fatal("stale session")
	}
	if e := r.pc.Revoke("lab"); e != nil {
		t.Fatal(e)
	}
	if code, _ := r.rpc(path, token, "tools/list", "{}"); code != 404 {
		t.Fatal("access after revoke")
	}
}

func TestAgentFileRoundTrip(t *testing.T) {
	rights := []string{"list", "read", "download", "upload"}
	r := mockRDP(t, rights, rights)
	peer := r.h.terminals["lab"]
	id, _ := r.connect(t, 7)
	data := bytes.Repeat([]byte("sample"), 180000)
	for _, p := range []struct{ m, from, to string }{{"upload", "send", "in"}, {"download", "out", "receive"}} {
		src, name := "Проба.xml", "Отчёт.xml"
		if e := os.WriteFile(filepath.Join(r.folder, p.from, src), data, 0600); e != nil {
			t.Fatal(e)
		}
		key, _ := uuid.NewV7()
		request := func(dest string) object {
			raw, _ := json.Marshal(object{"session": id, "request_id": key.String(), "source": src, "target": dest})
			return peer.invoke(t.Context(), p.m, raw)
		}
		if out := request(name); out["success"] != true {
			t.Fatal(out)
		}
		eventuallyAgent(t, func() bool {
			op, e := r.h.ledger.Get(peer.peer.PairID(), key.String())
			if e != nil {
				t.Fatal(e)
			}
			return op.Final() || op.State == rdpops.Unknown
		})
		status := request(name)
		if status["state"] != "succeeded" || status["sha256"] != rdplink.Fingerprint(data) {
			t.Fatal(status)
		}
		if request("другой.xml")["error"] != "request_conflict" {
			t.Fatal("key was reused")
		}
		result, e := os.ReadFile(filepath.Join(r.folder, p.to, name))
		if e != nil || !bytes.Equal(result, data) {
			t.Fatal("different bytes")
		}
	}
	b, _ := json.Marshal(peer.monitorSnapshot())
	for _, v := range []string{"Отчёт.xml", "Проба.xml", id, peer.peer.Token} {
		if bytes.Contains(b, []byte(v)) {
			t.Fatal("private monitor data")
		}
	}
}

func TestAgentFileReceiptAfterRestart(t *testing.T) {
	rights := []string{"download", "upload"}
	r := mockRDP(t, rights, rights)
	session, disconnect := r.connect(t, 1)
	peer := r.h.terminals["lab"]
	type sample struct {
		method, dir, name string
		data              []byte
		id                string
		updated           any
	}
	files := []sample{
		{method: "upload", dir: "send", name: "private-send.xml", data: []byte("<sample/>")},
		{method: "download", dir: "out", name: "private-receive.xml", data: bytes.Repeat([]byte("X"), 200000)},
		{method: "download", dir: "out", name: "private-empty.xml"},
	}
	send := func(f sample) object {
		args, _ := json.Marshal(object{"session": session, "request_id": f.id, "source": f.name, "target": "copy-" + f.name})
		return peer.invoke(t.Context(), f.method, args)
	}
	status := func(id string) object {
		args, _ := json.Marshal(object{"request_id": id})
		return peer.invoke(t.Context(), "task_status", args)
	}
	for i := range files {
		f := &files[i]
		f.id = rdpKey(t)
		if err := os.WriteFile(filepath.Join(r.folder, f.dir, f.name), f.data, 0600); err != nil {
			t.Fatal(err)
		}
		if got := send(*f); got["success"] != true {
			t.Fatal(got)
		}
		eventuallyAgent(t, func() bool {
			s := status(f.id)
			if s["state"] == "failed" || s["state"] == "unknown" {
				t.Fatal(s)
			}
			return s["state"] == "succeeded"
		})
		f.updated = status(f.id)["updated_ms"]
	}
	// Legacy successes have no size. They must not be reported as empty files.
	legacy := rdpKey(t)
	owner := peer.peer.PairID()
	if _, _, err := r.h.ledger.Reserve(owner, legacy, "upload", rdpops.Hash("old"), rdpops.Hash("old")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.h.ledger.Update(owner, legacy, rdpops.Succeeded); err != nil {
		t.Fatal(err)
	}
	disconnect()
	r.h.close()
	journal, err := os.ReadFile(filepath.Join(r.pc.Dir, "operations.db"))
	if err != nil || bytes.Contains(journal, []byte("private-")) || bytes.Contains(journal, files[0].data) {
		t.Fatal("journal unreadable or contains file name or payload", err)
	}
	h, err := agentsWithProfile(t.Context(), r.h.cfg, nil, r.pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.close)
	r.h, peer = h, h.terminals["lab"]
	check := func(f sample, got object) {
		t.Helper()
		size := int64(len(f.data))
		if got["state"] != "succeeded" || got["updated_ms"] != f.updated || got["size"] != size || got["offset"] != size ||
			got["sha256"] != rdplink.Fingerprint(f.data) || got["target"] != nil || got["result_available"] != true {
			t.Errorf("missing or changed receipt for %s: %v", f.method, got)
		}
	}
	// No connected terminal and no cached job at this point.
	for _, f := range files {
		check(f, status(f.id))
		params := fmt.Sprintf(`{"name":"rdp_task_status","arguments":{"request_id":"%s"}}`, f.id)
		code, body := r.rpc("/mcp/rdp?terminal=lab", peer.peer.Token, "tools/call", params)
		if code != 200 || !strings.Contains(body, rdplink.Fingerprint(f.data)) || strings.Contains(body, f.name) {
			t.Errorf("offline MCP receipt for %s, HTTP %d", f.method, code)
		}
	}
	if old := status(legacy); old["state"] != "succeeded" || old["result_available"] != false ||
		old["size"] != nil || old["offset"] != nil || old["sha256"] != nil {
		t.Errorf("legacy result: %v", old)
	}
	jobs := map[string]object{}
	for _, row := range peer.monitorSnapshot()["jobs"].([]object) {
		jobs[row["request_id"].(string)] = row
	}
	if len(jobs) != len(files)+1 || jobs[legacy]["size"] != nil || jobs[legacy]["offset"] != nil {
		t.Errorf("legacy monitor: %v", jobs[legacy])
	}
	session, disconnect = r.connect(t, 2)
	for _, f := range files {
		j, size := jobs[f.id], int64(len(f.data))
		if j["size"] != size || j["offset"] != size || j["sha256"] != nil || j["target"] != nil {
			t.Errorf("monitor: %v", j)
		}
		check(f, send(f))
	}
	peer.mu.Lock()
	n := len(peer.jobs)
	peer.mu.Unlock()
	if n != 0 {
		t.Fatal("duplicate transfer started after restart")
	}
	disconnect()
	h.close()
	restricted := h.cfg
	opts := restricted.AgentTerminals["lab"]
	opts.Allow = []string{"download"}
	restricted.AgentTerminals = map[string]agentOptions{"lab": opts}
	h, err = agentsWithProfile(t.Context(), restricted, nil, r.pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.close)
	r.h, peer = h, h.terminals["lab"]
	if denied := status(files[0].id); denied["error"] != "not_allowed" || denied["sha256"] != nil {
		t.Fatal("revoked upload grant still exposes a receipt")
	}
	check(files[1], status(files[1].id))
	for _, row := range peer.monitorSnapshot()["jobs"].([]object) {
		if row["method"] == "upload" {
			t.Fatal("monitor shows an operation outside the current grants")
		}
	}
}

func TestAgentFileReceiptWriteFailure(t *testing.T) {
	for _, tc := range []struct{ method, from, to string }{{"upload", "send", "in"}, {"download", "out", "receive"}} {
		t.Run(tc.method, func(t *testing.T) {
			r := mockRDP(t, []string{tc.method}, []string{tc.method})
			session, _ := r.connect(t, 3)
			peer := r.h.terminals["lab"]
			db, err := sql.Open("sqlite", filepath.Join(r.pc.Dir, "operations.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TRIGGER reject_receipt BEFORE INSERT ON file_receipts BEGIN SELECT RAISE(FAIL,'test fault'); END`); err != nil {
				t.Fatal(err)
			}
			// Also exercise a persistent fault that stops the fallback write.
			doubleFault := tc.method == "download"
			if doubleFault {
				if _, err := db.Exec(`CREATE TRIGGER reject_unknown BEFORE UPDATE ON operations WHEN NEW.state='unknown' BEGIN SELECT RAISE(FAIL,'test fault'); END`); err != nil {
					t.Fatal(err)
				}
			}
			body := []byte("<unique/>")
			src, dest := "input.xml", "published.xml"
			if err := os.WriteFile(filepath.Join(r.folder, tc.from, src), body, 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(r.folder, tc.to, dest)
			id := rdpKey(t)
			run := func(key string) object {
				return peer.invoke(t.Context(), tc.method, rdpInput(object{"session": session, "request_id": key, "source": src, "target": dest}))
			}
			status := func() object {
				return peer.invoke(t.Context(), "task_status", rdpInput(object{"request_id": id}))
			}
			if out := run(id); out["success"] != true {
				t.Fatal(out)
			}
			eventuallyAgent(t, func() bool { return status()["state"] == "unknown" })
			if out := status(); out["reason"] != "journal_unavailable" || out["sha256"] != nil {
				t.Fatal("false receipt", out)
			}
			if rows := peer.monitorSnapshot()["jobs"].([]object); len(rows) != 1 || rows[0]["state"] != "unknown" {
				t.Fatal("stale worker in monitor", rows)
			}
			original, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if out := run(rdpKey(t)); out["error"] != "target_busy" {
				t.Fatal("ambiguous destination not held", out)
			}
			if _, err := db.Exec("DROP TRIGGER reject_receipt"); err != nil {
				t.Fatal(err)
			}
			if doubleFault {
				if out := run(id); out["error"] != "journal_unavailable" {
					t.Fatal("resumed without a writable journal", out)
				}
				if _, err := db.Exec("DROP TRIGGER reject_unknown"); err != nil {
					t.Fatal(err)
				}
			}
			if out := run(id); out["success"] != true {
				t.Fatal(out)
			}
			eventuallyAgent(t, func() bool { return status()["state"] == "succeeded" })
			current, err := os.Stat(path)
			if err != nil || !os.SameFile(original, current) || status()["sha256"] != rdplink.Fingerprint(body) {
				t.Fatal("receiver did not confirm the original file", err)
			}
		})
	}
}
