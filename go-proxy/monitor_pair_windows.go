package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
)

// Independent of the read-only monitor login. Only the initiating Windows
// logon can request a local consent prompt. No reusable secret in the URL.
type pairOwner struct {
	mu          sync.Mutex
	key         string
	pid         uint32
	until, next time.Time
	prompting   bool
	approve     func(string) bool
	owner       func(*http.Request) uint32
}

var clientRows = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

func browserPID(client, server uint16) uint32 {
	const connections = 4 // TCP_TABLE_OWNER_PID_CONNECTIONS
	var size uint32 = 4096
	for range 4 {
		if size < 4 || size > 4<<20 {
			return 0
		}
		b := make([]byte, size)
		code, _, _ := clientRows.Call(uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&size)), 0, windows.AF_INET, connections, 0)
		if code == uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
			continue
		}
		if code != 0 || size < 4 || int(size) > len(b) {
			return 0
		}
		n := binary.LittleEndian.Uint32(b)
		if n > (size-4)/24 {
			return 0
		}
		var found uint32
		for i := uint32(0); i < n; i++ {
			row := b[4+i*24:][:24]
			if binary.LittleEndian.Uint32(row) == 5 && binary.BigEndian.Uint32(row[4:]) == 0x7f000001 &&
				binary.BigEndian.Uint32(row[12:]) == 0x7f000001 && binary.BigEndian.Uint16(row[8:]) == client &&
				binary.BigEndian.Uint16(row[16:]) == server {
				if found != 0 {
					return 0
				}
				found = binary.LittleEndian.Uint32(row[20:])
			}
		}
		return found
	}
	return 0
}
func localBrowser(r *http.Request) uint32 {
	client, e := netip.ParseAddrPort(r.RemoteAddr)
	server, err := netip.ParseAddrPort(r.Host)
	if e != nil || err != nil || client.Addr() != netip.MustParseAddr("127.0.0.1") || server.Addr() != client.Addr() {
		return 0
	}
	pid := browserPID(client.Port(), server.Port())
	if pid == 0 {
		return 0
	}
	handle, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if e != nil {
		return 0
	}
	defer windows.CloseHandle(handle)
	var token windows.Token
	if windows.OpenProcessToken(handle, windows.TOKEN_QUERY, &token) != nil {
		return 0
	}
	defer token.Close()
	me := windows.GetCurrentProcessToken()
	owner, e := me.GetTokenUser()
	user, err := token.GetTokenUser()
	if e != nil || err != nil || user.User.Sid.String() != owner.User.Sid.String() {
		return 0
	}
	logon, e := dvcLogon(me)
	peer, err := dvcLogon(token)
	if e != nil || err != nil || logon != peer || pid != browserPID(client.Port(), server.Port()) {
		return 0
	}
	return pid
}
func approveLocal(label string) bool {
	title, _ := windows.UTF16PtrFromString("Toolkit · Управление терминалами")
	text, _ := windows.UTF16PtrFromString("Разрешить этой странице на 5 минут управлять подключениями терминалов, переходом на полный набор функций и выбором базы?\n\nМетка страницы: " + label + "\n\nЕсли вы не открывали управление или метка отличается, нажмите «Нет».")
	answer, e := windows.MessageBox(0, text, title, windows.MB_YESNO|windows.MB_ICONWARNING|windows.MB_DEFBUTTON2)
	return e == nil && answer == 6
}
func (a *pairOwner) open(r *http.Request, pid uint32, label string) string {
	a.mu.Lock()
	now := time.Now()
	if a.prompting || now.Before(a.next) {
		a.mu.Unlock()
		return ""
	}
	a.prompting = true
	a.next = now.Add(15 * time.Second)
	a.mu.Unlock()
	approve := a.approve
	if approve == nil {
		approve = approveLocal
	}
	ok := approve(label)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prompting = false
	if !ok || r.Context().Err() != nil || time.Since(now) > time.Minute {
		return ""
	}
	a.key = rand.Text()
	a.pid = pid
	a.until = time.Now().Add(5 * time.Minute)
	return a.key
}
func (a *pairOwner) valid(pid uint32, key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pid == pid && key != "" && time.Now().Before(a.until) && subtle.ConstantTimeCompare([]byte(key), []byte(a.key)) == 1
}

type pairRequest struct {
	Action  string
	Label   string
	ID      string
	Name    string
	Code    string
	Confirm string
}

func ownerPairID(t *agentTerminal) string {
	return rdpops.Hash("owner-selection", t.name, t.peer.PairID(), t.peer.Fingerprint)
}

func (m *proxyMonitor) managePair(w http.ResponseWriter, r *http.Request) {
	h := m.agentHub
	deny := func() { w.WriteHeader(http.StatusForbidden) }
	if h == nil || r.Method != "POST" || r.URL.RawQuery != "" || r.Header.Get("Origin") != "http://"+m.host ||
		r.Header.Get("Sec-Fetch-Site") != "same-origin" || r.Header.Get("Content-Type") != "application/json" ||
		r.Header.Get("X-Toolkit-Action") != "pair" || !m.authorized(r) || !h.configIntact() {
		deny()
		return
	}
	check := m.pairOwner.owner
	if check == nil {
		check = localBrowser
	}
	pid := check(r)
	if pid == 0 {
		deny()
		return
	}
	data, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	var req pairRequest
	if e != nil || rdplink.Decode(data, &req) != nil {
		w.WriteHeader(400)
		return
	}
	clear(data)
	if req.Action == "open" {
		if len(req.Label) != 8 || !rdplink.ValidName.MatchString(req.Label) {
			deny()
			return
		}
		key := m.pairOwner.open(r, pid, req.Label)
		if key == "" || !m.authorized(r) || check(r) != pid {
			deny()
			return
		}
		writeJSON(w, 200, object{"owner": key})
		return
	}
	if !m.pairOwner.valid(pid, r.Header.Get("X-Toolkit-Owner")) {
		deny()
		return
	}
	switch req.Action {
	case "list":
		var rows []object
		for name, t := range h.routes() {
			if t.authorized() {
				state := t.status()
				details := []object{}
				for _, s := range state["sessions"].([]object) {
					tools := []string{}
					if s["state"] == "online" {
						tools = s["tools"].([]string)
					}
					details = append(details, object{"state": s["state"], "last_seen_ms": safeTerminalTime(s["last_seen_ms"]), "tools": tools})
				}
				channels := m.pairChannels(t)
				if t.authorized() {
					row := object{"name": name, "sessions": len(details), "protocol": rdplink.Version, "details": details, "channels": channels}
					if !rdpenv.Dev {
						row["pair_id"] = ownerPairID(t)
						row["legacy"] = t.managed == nil

					}
					rows = append(rows, row)
				}
			}
		}
		for _, name := range h.pendingRevocations() {
			rows = append(rows, object{"name": name, "pending": true})
		}
		slices.SortFunc(rows, func(a, b object) int {
			if a["name"].(string) < b["name"].(string) {
				return -1
			}
			if a["name"] == b["name"] {
				return 0
			}
			return 1
		})
		writeJSON(w, 200, object{"invitations": h.invites.list(), "terminals": rows})
		return
	case "pair":
		if !rdplink.ValidName.MatchString(req.Name) || len(req.Code) != 6 || req.ID == "" {
			w.WriteHeader(400)
			return
		}
		e = h.invites.submit(r.Context(), req.ID, req.Name, req.Code)
	case "upgrade":
		t := h.routes()[req.Name]
		if rdpenv.Dev || t == nil || req.ID != ownerPairID(t) || !t.authorized() {
			deny()
			return
		}
		if req.Confirm != req.Name || t.managed != nil {
			deny()
			return
		}
		e = h.upgradePair(t.name, t.peer.Fingerprint)
	case "revoke":
		if !rdplink.ValidName.MatchString(req.Name) || req.Confirm != req.Name {
			deny()
			return
		}
		e = h.revokePair(req.Name)
	default:
		w.WriteHeader(400)
		return
	}
	switch {
	case e == nil:
		writeJSON(w, 200, object{"ok": true})
	case errors.Is(e, rdplink.ErrCode):
		writeJSON(w, 409, object{"error": "invalid"})
	case errors.Is(e, rdplink.ErrExpired):
		writeJSON(w, 410, object{"error": "expired"})
	case errors.Is(e, errRevokePending):
		writeJSON(w, 503, object{"error": "pending"})
	case errors.Is(e, errPairBusy):
		writeJSON(w, 409, object{"error": "busy"})
	case errors.Is(e, errPairStore):
		writeJSON(w, 503, object{"error": "storage"})
	case errors.Is(e, rdplink.ErrUncertain) || errors.Is(e, rdplink.ErrLost):
		writeJSON(w, 503, object{"error": "unknown"})
	default:
		writeJSON(w, 409, object{"error": "conflict"})
	}
}

// A channel must be visible and currently attached through the same mstsc.
// Suppress ambiguous tags and do not infer a relationship from names or jobs.
func (m *proxyMonitor) pairChannels(t *agentTerminal) []string {
	owned := map[pluginTag]*agentTerminal{}
	for _, terminal := range t.hub.routes() {
		terminal.mu.Lock()
		for _, s := range terminal.sessions {
			if s.tag == (pluginTag{}) || s.link.State() == "offline" {
				continue
			}
			if _, ok := owned[s.tag]; ok {
				owned[s.tag] = nil
			} else {
				owned[s.tag] = terminal
			}
		}
		terminal.mu.Unlock()
	}
	var names []string
	for name, c := range m.visible() {
		if c.obsolete || c.dvc == nil || !validChannel.MatchString(name) {
			continue
		}
		r := c.dvc
		r.mu.Lock()
		if r.name == name && r.active != nil && owned[r.active.plugin] == t && r.credentialValid() {
			names = append(names, name)
		}
		r.mu.Unlock()
	}
	slices.Sort(names)
	return names
}
