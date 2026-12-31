package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpproject"
	"toolkit-proxy/internal/rdpterminal"
)

func ownerFixture(t *testing.T, h *agentHub) *proxyMonitor {
	m := terminalFixture(t, false, false)
	m.connectAgents(h)
	m.pairOwner.owner = func(*http.Request) uint32 { return 17 }
	m.pairOwner.pid, m.pairOwner.key, m.pairOwner.until = 17, "test-only", time.Now().Add(time.Minute)
	return m
}

func ownerRequest(t *testing.T, m *proxyMonitor, input object, want int) string {
	t.Helper()
	req := httptest.NewRequest("POST", "http://"+m.host+"/ui/pair", strings.NewReader(string(rdpInput(input))))
	req.Header.Set("Origin", "http://"+m.host)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-Toolkit-Action", "pair")
	req.Header.Set("X-Toolkit-Owner", m.pairOwner.key)
	w := httptest.NewRecorder()
	m.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("owner %v status=%d want=%d", input["Action"], w.Code, want)
	}
	return w.Body.String()
}

func TestMonitorOwnerUpgrade(t *testing.T) {
	r := mockAccess(t, nil, nil, rdplink.Access{Mode: "observe"}, rdplink.Access{Mode: "observe"})
	m := ownerFixture(t, r.h)
	old := r.h.routes()["lab"]
	key := ownerPairID(old)
	body := object{"Action": "upgrade", "Name": "lab", "ID": key, "Confirm": "lab"}
	if rdpenv.Dev {
		ownerRequest(t, m, body, 403)
		return
	}
	if !strings.Contains(ownerRequest(t, m, object{"Action": "list"}, 200), key) {
		t.Fatal("owner decision missing")
	}
	body["Confirm"] = "other"
	ownerRequest(t, m, body, 403)
	body["Confirm"] = "lab"
	body["ID"] = "other"
	ownerRequest(t, m, body, 403)
	body["ID"] = key
	_, stop := r.connect(t, 4)
	ownerRequest(t, m, body, 409)
	if old != r.h.routes()["lab"] {
		t.Fatal("busy session switched")
	}
	stop()
	ownerRequest(t, m, body, 200)
	if now := r.h.routes()["lab"]; now == old || now.managed == nil || now.peer.PairID() != old.peer.PairID() {
		t.Fatal("unexpected identity")
	}
	ownerRequest(t, m, body, 403)
}

func TestHarnessOwnerClient(t *testing.T) {
	c := rdplaunch.Catalog{Platforms: []rdplaunch.Platform{{Client: "1cv8c", Version: "8.3.27.9"}}}
	for _, sample := range []struct{ mode, client, want string }{
		{"enterprise", "", "1cv8c"}, {"designer", "", ""}, {"enterprise", "1cv8", "1cv8"},
	} {
		request := rdpproject.Selection{Mode: sample.mode, Client: sample.client}
		projectClient(&request, c)
		if request.Client != sample.want {
			t.Fatal("incorrect client choice")
		}
	}
	c.Platforms = append(c.Platforms, rdplaunch.Platform{Client: "1cv8", Version: "8.3.27.8"})
	request := rdpproject.Selection{Version: "8.3.27.9"}
	projectClient(&request, c)
	if request.Client != "" {
		t.Fatal("explicit version must not cause a client switch")
	}
}

func TestHarnessOfflineSelection(t *testing.T) {
	for _, mode := range []string{"registry", "standalone"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			var h *dvcHub
			if mode == "registry" {
				reg := testRegistry(t, root, nil)
				idx, err := loadCatalog()
				if err != nil {
					t.Fatal(err)
				}
				cfg := defaultSettings()
				cfg.journal = filepath.Join(root, "operations.sqlite3")
				h, err = openDVC(cfg, reg.router, reg.lanes, reg, idx)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(h.j.close)
			} else {
				h = testDVCHub(t)
			}
			form := testHello()
			id, loc := form.DB, strings.Repeat("b", 64)
			form.DB = "v2:own:" + id + ":" + loc
			w := localDVC(t, h)
			readyDVC(t, h, w, boundDVC(t, h, w, form, nil))
			r := h.routes[form.Channel]
			r.mu.Lock()
			closed := r.active.stopped
			r.mu.Unlock()
			w.pipe.Close()
			<-closed
			m := &proxyMonitor{channels: map[string]channelInfo{form.Channel: {dvc: r}}}
			term := &agentTerminal{hub: &agentHub{dvc: h}}
			p := &ownerSelection{channel: form.Channel, location: loc, grant: agentProbe{LoginHash: strings.Repeat("c", 64)}}
			if got, probe, err := m.selectedChannel(term, &agentSession{}, p); err != nil || got != r || probe.Principal != form.Principal || probe.Binding != form.Binding || probe.Database != id {
				t.Fatalf("offline selection of admitted location: %v", err)
			}
			p.location = strings.Repeat("d", 64)
			if h.registry != nil {
				// A stale matching row in the DVC journal must never override the registry.
				if _, err := h.j.db.Exec("INSERT INTO database_home VALUES(?,'own',?,1)", id, p.location); err != nil {
					t.Fatal(err)
				}
			}
			if got, _, err := m.selectedChannel(term, &agentSession{}, p); got != nil || err != rdpproject.ErrMismatch {
				t.Fatal("wrong location accepted")
			}
		})
	}
}

func TestHarnessReferenceLifetime(t *testing.T) {
	if rdpenv.Dev {
		t.Skip("Standard only")
	}
	rig, _, _ := confirmedRig(t)
	term := rig.h.routes()["lab"]
	sid, dir := uuid.NewString(), t.TempDir()
	for _, test := range []struct {
		name, terminal, dir string
		offset              int64
	}{
		{"expired", "lab", dir, -301},
		{"future", "lab", dir, 60},
		{"other terminal", "other", dir, 0},
		{"profile", "lab", rig.pc.Dir, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := json.Marshal(projectReference{Directory: test.dir, Record: "only", Issued: time.Now().Unix() + test.offset})
			if err != nil {
				t.Fatal(err)
			}
			sealed, err := projectData(raw, test.terminal, sid, true)
			if err != nil {
				t.Fatal(err)
			}
			a := agentArgs{Session: sid, Project: harnessPrefix + base64.RawURLEncoding.EncodeToString(sealed)}
			if _, err := term.launchProject(a); err == nil {
				t.Fatal("invalid reference accepted")
			}
		})
	}
}

func TestHarnessOwnerSelection(t *testing.T) {
	if rdpenv.Dev {
		t.Skip("Standard only")
	}
	rig, roots, _ := confirmedRig(t)
	h := testDVCHub(t)
	rig.h.dvc = h
	m := ownerFixture(t, rig.h)
	m.configured = map[string]channelInfo{"test-a": {Connection: "rdp_dvc"}}
	h.connectMonitor(m)
	term := rig.h.routes()["lab"]
	src := t.TempDir()
	path := filepath.Join(src, ".v8-project.json")
	const raw = `{"default":"remote","databases":[{"id":"build","type":"file","path":"local","user":"LocalOnly","password":"other-secret"},{"id":"remote","aliases":["onetime"],"type":"server","server":"lab","ref":"Sample","user":"HarnessTest","password":"sample-secret","toolkit":{"mode":"dvc","terminal":"lab","channel":"test-a"}},{"id":"alternative","type":"server","server":"lab","ref":"Sample","user":"AnotherLogin"}]}`
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	write(raw)
	t.Chdir(src)
	loc := rdplink.Fingerprint([]byte(`["v1","server","lab",1541,"sample"]`))
	db := rdplaunch.Database{ID: uuid.NewString(), Target: rdplaunch.Target("server", "", "lab", "Sample"), Location: loc}
	cat := rdplaunch.Catalog{Databases: []rdplaunch.Database{db}, Platforms: []rdplaunch.Platform{{Version: "8.3.27.9", Client: "1cv8"}}}
	var calls atomic.Int32
	var dispatchOK atomic.Bool
	caps := term.options().Access.Handshake(term.caps, false)
	rig.serve = func(ctx context.Context, c net.Conn, _ *rdplink.Peer) error {
		return rdplink.Serve(ctx, c, caps, func() string { return "online" }, func(_ context.Context, method string, b json.RawMessage) (json.RawMessage, error) {
			if method == "list_1c" {
				return json.Marshal(cat)
			}
			var id string
			kind := "ensure_toolkit"
			switch method {
			case "ensure_toolkit", "start_1c":
				var act rdpterminal.Action
				if rdplink.Decode(b, &act) != nil || act.Start == nil {
					return nil, rdplink.ErrDenied
				}
				q := act.Start
				id = act.ID
				kind = method
				ok := q.User == "HarnessTest" && q.Password == "sample-secret" && q.Target == db.Target && q.ID == db.ID
				for _, s := range []string{"LocalOnly", "other-secret", "AnotherLogin", "databases", ".v8-project.json", loc} {
					if strings.Contains(string(b), s) {
						ok = false
					}
				}
				switch calls.Add(1) {
				case 1:
					ok = ok && q.Mode == "designer" && q.Toolkit == "" && !q.Debug
				case 2:
					ok = ok && q.Mode == "enterprise" && q.Toolkit == "" && !q.Debug
				case 3:
					ok = ok && q.Mode == "enterprise" && q.Toolkit == "dvc" && q.Channel == "test-a" && q.Debug
				default:
					ok = false
				}
				if !ok {
					dispatchOK.Store(false)
				}
			case "task_status":
				if json.Unmarshal(b, &id) != nil {
					return nil, rdplink.ErrDenied
				}
			default:
				return nil, rdplink.ErrDenied
			}
			if kind == "start_1c" {
				return json.Marshal(rdpterminal.Report{Operation: rdpops.Operation{ID: id, Kind: kind, State: rdpops.Succeeded}})
			}
			return json.Marshal(rdpterminal.Report{Operation: rdpops.Operation{ID: id, Kind: kind, State: rdpops.Running}, Process: &rdplaunch.Status{PID: 1234, State: "running", Window: true, Debug: "ready"}})
		})
	}
	dispatchOK.Store(true)
	sid, stop := rig.connect(t, 9)
	defer stop()
	ownerRequest(t, m, object{"Action": "project", "Name": "lab", "ID": ownerPairID(term)}, 400)
	if term.allowProject(roots.Receive) {
		t.Fatal("exchange allowed as project")
	}
	local := func(names ...string) string {
		t.Helper()
		var out strings.Builder
		if err := localProject(append([]string{"lab", sid}, names...), &out); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out.String())
	}
	handle := local("onetime")
	other := local("alternative")
	project := agentArgs{Session: sid, Project: handle}
	p, err := term.launchProject(project)
	if err != nil || p.record != "remote" {
		t.Fatalf("local project selection: %v", err)
	}
	for _, bad := range []agentArgs{
		{Session: uuid.NewString(), Project: handle}, {Session: sid, Project: handle + "x"},
		{Session: sid, Project: src}, {Session: sid, Project: harnessPrefix},
	} {
		if _, err := term.launchProject(bad); err == nil {
			t.Fatal("foreign project accepted")
		}
	}
	if p2, err := term.launchProject(agentArgs{Session: sid, Project: other}); err != nil || p2.record != "alternative" || p.record != "remote" {
		t.Fatal("concurrent selection replaced")
	}
	if err := localProject([]string{"other", sid, "remote"}, &strings.Builder{}); err == nil {
		t.Fatal("foreign terminal accepted")
	}
	if err := localProject([]string{"lab", sid, "missing"}, &strings.Builder{}); err == nil {
		t.Fatal("unknown record fell back to default")
	}
	list := term.invoke(t.Context(), "list_1c", rdpInput(object{"session": sid}))
	if list["selected_project"] != nil {
		t.Fatal("project must not be exposed to other callers")
	}
	start := func(method string, a object) object { return term.invoke(t.Context(), method, rdpInput(a)) }
	for _, mode := range []string{"designer", "enterprise"} {
		id := rdpKey(t)
		args := object{"session": sid, "request_id": id, "project": p.handle, "mode": mode, "database": "alternative"}
		if start("start_1c", args)["success"] == true {
			t.Fatal("wrong login")
		}
		args["database"] = "onetime"
		params := string(rdpInput(object{"name": "rdp_start_1c", "arguments": args}))
		code, body := rig.rpc("/mcp/rdp?terminal=lab", term.peer.Token, "tools/call", params)
		if code != 200 || !strings.Contains(body, `"success":true`) || strings.Contains(body, handle) {
			t.Fatal("start failed or exposed local reference", code)
		}
		eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), id, "")["state"] == "succeeded" })
	}
	write(strings.Replace(raw, "sample-secret", "sample-replac", 1))
	args := object{"session": sid, "request_id": rdpKey(t), "project": p.handle, "dbgs": true}
	if start("ensure_toolkit", args)["success"] == true {
		t.Fatal("changed project accepted")
	}
	write(raw)
	write(strings.Replace(raw, `"user":"AnotherLogin"`, `"user":"AnotherLogin","toolkit":{"mode":"dvc","channel":"test-a","terminal":"lab"}`, 1))
	ambiguous := object{"session": sid, "request_id": rdpKey(t), "project": local()}
	if got := start("ensure_toolkit", ambiguous); got["success"] == true || got["error"] != "choose_channel" {
		t.Fatal("ambiguous channel accepted", got["error"])
	}
	write(raw)
	args["channel"] = "other"
	if start("ensure_toolkit", args)["success"] == true {
		t.Fatal("foreign channel accepted")
	}
	delete(args, "channel")
	key := rdpKey(t)
	args["request_id"] = key
	if got := start("ensure_toolkit", args); got["success"] != true {
		t.Fatal("debug start", got["error"])
	}
	eventuallyAgent(t, func() bool { return term.taskStatus(t.Context(), key, "")["state"] == "running" })
	form := testHello()
	form.DB = "v2:own:" + form.DB + ":" + loc
	wire := taggedDVC(t, h, pluginTag{9})
	gen := boundDVC(t, h, wire, form, nil)
	readyDVC(t, h, wire, gen)
	// The first binding becomes available on a status poll without an
	// additional launch request, owner dialog or project selection.
	firstProbe := make(chan object, 1)
	go func() { firstProbe <- term.taskStatus(t.Context(), key, sid) }()
	firstCommand := receiveDVC(t, wire, dRequest)
	resultDVC(t, wire, gen, firstCommand, "42")
	if got := <-firstProbe; got["toolkit"] != "ready" || calls.Load() != 3 {
		t.Fatal("automatic first probe", got["toolkit"], calls.Load())
	}
	readyDVC(t, h, wire, gen)
	args["project"] = local()
	active := h.routes[form.Channel]
	result := make(chan object, 1)
	probe := func() { result <- start("ensure_toolkit", args) }
	go probe()
	command := receiveDVC(t, wire, dRequest)
	if !strings.Contains(string(rdpInput(command)), "ВЫБРАТЬ 42 КАК Ответ") {
		t.Fatal("unexpected query")
	}
	resultDVC(t, wire, gen, command, "42")
	ok := <-result
	if ok["toolkit"] != "ready" || calls.Load() != 3 || !dispatchOK.Load() {
		t.Fatal("launch or readiness", ok["toolkit"], calls.Load())
	}
	readyDVC(t, h, wire, gen)
	active.mu.Lock()
	active.active.location = strings.Repeat("f", 64)
	active.mu.Unlock()
	if got := start("ensure_toolkit", args); got["success"] == true || got["error"] != "target_mismatch" {
		t.Fatal("wrong address", got["error"])
	}
	active.mu.Lock()
	active.active.location = loc
	active.mu.Unlock()
	go probe()
	command = receiveDVC(t, wire, dRequest)
	write(strings.Replace(raw, "sample-secret", "sample-replac", 1))
	resultDVC(t, wire, gen, command, "42")
	if (<-result)["toolkit"] == "ready" {
		t.Fatal("registry changed during probe")
	}
	write(raw)
	readyDVC(t, h, wire, gen)
	go probe()
	command = receiveDVC(t, wire, dRequest)
	active.mu.Lock()
	active.active.location = strings.Repeat("f", 64)
	active.mu.Unlock()
	resultDVC(t, wire, gen, command, "42")
	if (<-result)["toolkit"] == "ready" || calls.Load() != 3 {
		t.Fatal("changed channel accepted")
	}
	write(strings.Replace(raw, "sample-secret", "sample-replac", 1))
	args["request_id"] = rdpKey(t)
	if start("ensure_toolkit", args)["success"] == true || calls.Load() != 3 {
		t.Fatal("previous handle accepted after replacement")
	}
	body := ownerRequest(t, m, object{"Action": "list"}, 200)
	data, err := os.ReadFile(filepath.Join(rig.pc.Dir, "operations.db"))
	if err != nil {
		t.Fatal(err)
	}
	dataSet := string(data) + body + string(rdpInput(term.monitorSnapshot())) + string(rdpInput(ok)) + string(rdpInput(list))
	for _, s := range []string{"HarnessTest", "LocalOnly", "sample-secret", "other-secret", loc, term.peer.Token, active.token, handle, other, src, ".v8-project.json"} {
		if strings.Contains(dataSet, s) {
			t.Fatal("unexpected private data")
		}
	}
}
