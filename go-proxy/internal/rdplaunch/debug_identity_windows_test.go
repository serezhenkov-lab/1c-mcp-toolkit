package rdplaunch

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

func debugTestProcess(t *testing.T, pid uint32) *Process {
	t.Helper()
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	p := &Process{handle: h, pid: pid, created: creationTime(h)}
	t.Cleanup(func() { p.Close() })
	return p
}

// Opt in only with a dedicated development fixture. The test observes its
// already running children. It never takes ownership of their lifetimes.
func TestLiveDebugIdentity(t *testing.T) {
	if os.Getenv("TOOLKIT_TEST_DBGS_PORT") == "" {
		t.Skip("requires a dedicated dbgs with one test client")
	}
	read := func(name string) int {
		n, err := strconv.Atoi(os.Getenv("TOOLKIT_TEST_DBGS_" + name))
		if err != nil || n <= 0 || n > 2147483647 {
			t.Fatal("invalid test option", name)
		}
		return n
	}
	port, number := read("PORT"), read("SESSION")
	client, user, ref := os.Getenv("TOOLKIT_TEST_DBGS_CLIENT"), os.Getenv("TOOLKIT_TEST_DBGS_USER"), os.Getenv("TOOLKIT_TEST_DBGS_ALIAS")
	if ref == "DefAlias" {
		ref = ""
	}
	if port < 1024 || port > 65535 || user == "" || client != "1cv8" && client != "1cv8c" {
		t.Fatal("missing test client or invalid port")
	}
	server := debugTestProcess(t, uint32(read("PID")))
	p := debugTestProcess(t, uint32(read("CLIENT_PID")))
	s := debugSession{port: uint16(port), server: server, expected: expectedDebugClient(client, user, ref)}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var rows []debugTarget
	if p.status(noWindow).State != "running" || !s.connected(p.pid) || !s.inspect(ctx, s.expected.alias, &rows) ||
		!s.connected(p.pid) || p.status(noWindow).State != "running" {
		t.Fatal("dbgs or client unavailable")
	}
	id, err := s.expected.identify(rows, number, port)
	if err != nil {
		for _, row := range rows {
			t.Log("client flags", row.Type == "ManagedClient", row.Type == "Client", row.Number == number, row.Server == strconv.FormatBool(s.expected.server), strings.EqualFold(row.User, user), strings.EqualFold(row.Alias, s.expected.alias))
		}
		t.Fatal(err)
	}
	t.Logf("type=%s base=%.5x target=%.5x session=%.5x", id.Type, sha256.Sum256([]byte(id.BaseID)), sha256.Sum256([]byte(id.TargetID)), sha256.Sum256([]byte(id.SessionID)))
}

func TestAgentDebugIdentity(t *testing.T) {
	want := expectedDebugClient("1cv8c", "ToolkitTester", "")
	client := debugTarget{ID: uuid.NewString(), BaseID: uuid.NewString(), SessionID: uuid.NewString(),
		Type: "ManagedClient", Number: 7, User: "ToolkitTester", Alias: "DefAlias", Server: "false"}
	peer := client
	peer.Type = "ServerEmulation"
	got, err := want.identify([]debugTarget{peer, client}, 7, 18081)
	if err != nil || got.TargetID != client.ID || got.BaseID != client.BaseID || got.SessionID != client.SessionID ||
		got.Type != client.Type || got.Alias != client.Alias || got.Number != 7 || got.Port != 18081 {
		t.Fatal("wrong file identity")
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), client.User) {
		t.Fatal("login disclosed")
	}
	for _, mutate := range []func(*debugTarget){
		func(t *debugTarget) { t.ID = uuid.Nil.String() },
		func(t *debugTarget) { t.BaseID = "missing" },
		func(t *debugTarget) { t.SessionID = "" },
		func(t *debugTarget) { t.Alias = "other" },
		func(t *debugTarget) { t.Server = "true" },
		func(t *debugTarget) { t.User = "other" },
		func(t *debugTarget) { t.Number++ },
		func(t *debugTarget) { t.Type = "Client" },
	} {
		wrong := client
		mutate(&wrong)
		for _, rows := range [][]debugTarget{{wrong}, {wrong, client}} {
			if v, err := want.identify(rows, 7, 18081); err == nil || v != (DebugIdentity{}) {
				t.Fatal("mismatch or ambiguous target accepted")
			}
		}
	}
	for _, rows := range [][]debugTarget{nil, {peer}, {client, {Type: "WEBClient"}}} {
		if _, err := want.identify(rows, 7, 18081); err == nil {
			t.Fatal("missing client or mixed service accepted")
		}
	}
	client.Type = "Client"
	if _, err := expectedDebugClient("1cv8", client.User, "").identify([]debugTarget{client}, 7, 18081); err != nil {
		t.Fatal("thick client rejected")
	}
	client.Type, client.Server, client.Alias = "ManagedClient", "true", "testref"
	if id, err := expectedDebugClient("1cv8c", client.User, "TestRef").identify([]debugTarget{client}, 7, 18081); err != nil || id.Alias != "TestRef" {
		t.Fatal("registered alias not preserved")
	}
}

func TestDebugClientConnection(t *testing.T) {
	const port = 18081
	row := func(local, remote uint16, pid uint32) []byte {
		b := make([]byte, 24)
		binary.LittleEndian.PutUint32(b, 5)
		binary.BigEndian.PutUint32(b[4:], 0x7f000001)
		binary.BigEndian.PutUint16(b[8:], local)
		binary.BigEndian.PutUint32(b[12:], 0x7f000001)
		binary.BigEndian.PutUint16(b[16:], remote)
		binary.LittleEndian.PutUint32(b[20:], pid)
		return b
	}
	makeTable := func(rows ...[]byte) []byte {
		table := binary.LittleEndian.AppendUint32(nil, uint32(len(rows)))
		for _, b := range rows {
			table = append(table, b...)
		}
		return table
	}
	a, b := row(60000, port, 17), row(port, 60000, 29)
	if !debugConnection(makeTable(a, b), port, 17, 29) {
		t.Fatal("connection rejected")
	}
	closing := row(60000, port, 17)
	closing[0] = 8
	for _, table := range [][]byte{nil, makeTable(a), makeTable(b), makeTable(a, b)[:51], makeTable(closing, b),
		makeTable(a, row(port, 60001, 29)), makeTable(a, row(port, 60000, 1)), makeTable(a, b, row(60003, port, 2))} {
		if debugConnection(table, port, 17, 29) {
			t.Fatal("foreign or unconfirmed socket accepted")
		}
	}
}

func TestDebugIdentityProbe(t *testing.T) {
	for _, mode := range []string{"success", "redirect", "malformed", "oversized", "cancel", "detach_error"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var mu sync.Mutex
			var commands []string
			var ui string
			client := debugTarget{ID: uuid.NewString(), BaseID: uuid.NewString(), SessionID: uuid.NewString(),
				Type: "ManagedClient", Number: 7, User: "Tester", Alias: "DefAlias", Server: "undefined"}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var req struct {
					Alias string `xml:"infoBaseAlias"`
					ID    string `xml:"idOfDebuggerUI"`
				}
				if r.Method != "POST" || r.URL.Path != "/e1crdbg/rdbg" || xml.NewDecoder(r.Body).Decode(&req) != nil ||
					req.Alias != client.Alias || !validID.MatchString(req.ID) || ui != "" && req.ID != ui {
					t.Error("bad request or UI changed")
				}
				ui = req.ID
				cmd := r.URL.Query().Get("cmd")
				commands = append(commands, cmd)
				switch cmd {
				case "attachDebugUI":
					fmt.Fprint(w, "<response><result>registered</result></response>")
				case "getDbgAllTargetStates":
					switch mode {
					case "redirect":
						http.Redirect(w, r, "/forbidden", http.StatusFound)
					case "malformed":
						fmt.Fprint(w, "<response>")
					case "oversized":
						fmt.Fprint(w, strings.Repeat(" ", 256<<10))
						fallthrough
					default:
						if mode == "cancel" {
							cancel()
						}
						fmt.Fprint(w, "<response><item>")
						xml.NewEncoder(w).EncodeElement(client, xml.StartElement{Name: xml.Name{Local: "targetID"}})
						fmt.Fprint(w, "</item></response>")
					}
				case "detachDebugUI":
					if mode == "detach_error" {
						w.WriteHeader(http.StatusInternalServerError)
					}
				default:
					t.Error("unexpected command")
				}
			}))
			defer srv.Close()
			port := srv.Listener.Addr().(*net.TCPAddr).Port
			server, p := debugTestProcess(t, windows.GetCurrentProcessId()), debugTestProcess(t, windows.GetCurrentProcessId())
			p.debug = &debugSession{server: server, port: uint16(port), expected: expectedDebugClient("1cv8c", client.User, "")}
			defer func() { p.debug = nil }()
			if _, err := p.DebugIdentity(ctx, 7, port); err == nil {
				t.Fatal("accepted a listener without a connected client")
			}
			conn, err := net.Dial("tcp4", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := p.DebugIdentity(ctx, 7, port+1); err == nil {
				t.Fatal("wrong port accepted")
			}
			id, err := p.DebugIdentity(ctx, 7, port)
			if mode == "success" {
				if err != nil || id.BaseID != client.BaseID {
					t.Fatal("valid identity denied")
				}
			} else if err == nil || id != (DebugIdentity{}) {
				t.Fatal("invalid probe accepted")
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(commands, []string{"attachDebugUI", "getDbgAllTargetStates", "detachDebugUI"}) {
				t.Fatal("missing cleanup or unexpected target access", commands)
			}
		})
	}
}
