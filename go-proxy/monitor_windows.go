package main

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"toolkit-proxy/internal/rdpenv"
)

//go:embed monitor/*
var monitorUI embed.FS

type monitorSettings struct {
	Terminals       []string               `json:"terminals,omitempty"`
	AllowManagement bool                   `json:"allow_management,omitempty"`
	Enabled         bool                   `json:"enabled"`
	UsePassword     bool                   `json:"use_password"`
	PasswordHash    string                 `json:"password_hash,omitempty"`
	Channels        map[string]channelInfo `json:"channels"`
	Labels          map[string]channelInfo `json:"labels,omitempty"`
	DatabaseLabels  map[string]string      `json:"database_labels,omitempty"`
}
type channelInfo struct {
	obsolete   bool
	dvc        *dvcRoute
	linkedDVC  *dvcRoute
	historyKey string
	linkedKey  string
	Project    string `json:"project"`
	Title      string `json:"title"`
	Ticket     int    `json:"ticket"`
	Purpose    string `json:"purpose"`
	Connection string `json:"connection"`
	Details    bool   `json:"details"`
}

type proxyMonitor struct {
	dvc            *dvcHub
	pairOwner      pairOwner
	agentHub       *agentHub
	agents         monitorAgents
	mainJournal    *journal
	rdpJournal     *journal
	homes          *databaseHomes
	removal        *channelRemoval
	management     bool
	actions        map[string]channelAction
	previews       map[string]actionPreview // protected by auth
	rdpEnabled     bool
	autoRegister   bool
	explicitScope  bool
	configured     map[string]channelInfo
	labels         map[string]channelInfo
	databaseLabels map[string]string
	channels       map[string]channelInfo
	lookup         func(string) *lane
	history        *callHistory
	host           string
	configPath     string
	usePassword    bool
	password       *monitorPassword
	checking       sync.Mutex
	failures       int
	retryAfter     time.Time
	auth           sync.Mutex
	token          string
	expires        time.Time
}

func validMonitorInfo(name string, c channelInfo) bool {
	return validChannel.MatchString(name) && (c.Project == "" || validChannel.MatchString(c.Project)) &&
		(c.Title == "" || c.Project != "" && basePattern.MatchString(c.Title)) &&
		(c.Purpose == "" || basePattern.MatchString(c.Purpose)) && c.Ticket >= 0 && c.Ticket <= 999999999
}

// Apply metadata only after visibility and transport have been determined.
// A label cannot enable detailed logging or reassign a route to another project.
func (c channelInfo) withLabel(label channelInfo) channelInfo {
	if c.Project == "" && c.Title == "" && c.Ticket == 0 {
		c.Project, c.Title, c.Ticket = label.Project, label.Title, label.Ticket
	}
	if c.Purpose == "" {
		c.Purpose = label.Purpose
	}
	if c.Connection == "file" && (label.Connection == "local" || label.Connection == "rdp") {
		c.Connection = label.Connection
	}
	return c
}

func monitorChannels(cfg settings) (map[string]channelInfo, error) {
	if !validMonitorTerminals(cfg.Monitor.Terminals) {
		return nil, errors.New("invalid monitor terminals")
	}
	if len(cfg.Monitor.DatabaseLabels) > 512 {
		return nil, errors.New("too many database labels")
	}
	for id, title := range cfg.Monitor.DatabaseLabels {
		if !databaseID.MatchString(id) || !configTitle.MatchString(title) || strings.TrimSpace(title) == "" {
			return nil, errors.New("invalid monitor database label")
		}
	}
	if len(cfg.Monitor.Labels) > 512 {
		return nil, errors.New("too many monitor labels")
	}
	for name, c := range cfg.Monitor.Labels {
		if !validMonitorInfo(name, c) || c.Details || !slices.Contains([]string{"", "file", "local", "rdp", "http"}, c.Connection) {
			return nil, errors.New("invalid monitor label")
		}
	}
	scope := make(map[string]channelInfo)
	// An explicit map is the complete allowlist, including channels without a project.
	if cfg.Monitor.Channels == nil {
		for _, name := range cfg.Channels {
			scope[name] = channelInfo{Connection: "file"}
		}
		if cfg.httpChannel != "" {
			scope[cfg.httpChannel] = channelInfo{Connection: "http"}
		}
	}
	for name, c := range cfg.Monitor.Channels {
		file := slices.Contains(cfg.Channels, name)
		if cfg.AutoRegister && name != cfg.httpChannel && slices.Contains([]string{"file", "local", "rdp"}, c.Connection) {
			file = true
		}
		if c.Connection == "" {
			if file {
				c.Connection = "file"
			} else {
				c.Connection = "http"
			}
		}
		if c.Connection == "rdp_dvc" {
			// Publish only an actual binding, never a placeholder by name.
			if !validMonitorInfo(name, c) || file || name == cfg.httpChannel {
				return nil, errors.New("invalid monitor mapping")
			}
			continue
		}
		if !validMonitorInfo(name, c) ||
			(!file && c.Connection != "http") || (file && !slices.Contains([]string{"file", "local", "rdp"}, c.Connection)) {
			return nil, errors.New("invalid monitor mapping")
		}
		scope[name] = c
	}
	if len(scope) > 512 || len(cfg.Monitor.Channels) > 512 {
		return nil, errors.New("invalid monitor scope")
	}
	for name, c := range scope {
		scope[name] = c.withLabel(cfg.Monitor.Labels[name])
	}
	return scope, nil
}

// Create with a protected, inheritable owner-only DACL. Never adopt a pre-existing
// directory with different permissions, owner or a reparse point.
func privateMonitorDir(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sid := user.User.Sid.String()
	acl := "D:P(A;OICI;FA;;;" + sid + ")"
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + acl)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	if err = windows.CreateDirectory(p, &sa); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return err
	}
	if err = plain(path, true); err != nil {
		return err
	}
	actual, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	if actual.String() != sd.String() {
		return errors.New("unexpected monitor ACL")
	}
	return nil
}

func monitorDir(port int) (string, error) {
	root, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "1C-MCP-Toolkit-monitor-"+strconv.Itoa(port)+rdpenv.Suffix)
	return dir, privateMonitorDir(dir)
}

func startMonitor(cfg settings, lookup func(string) *lane) (*proxyMonitor, error) {
	scope, err := monitorChannels(cfg)
	if err != nil {
		return nil, err
	}
	dir, err := monitorDir(cfg.Port)
	if err != nil {
		return nil, err
	}
	configPath, err := filepath.Abs(cfg.configPath)
	if err != nil {
		return nil, err
	}
	m := &proxyMonitor{host: "127.0.0.1:" + strconv.Itoa(cfg.Port), channels: scope, lookup: lookup, usePassword: cfg.Monitor.UsePassword, configPath: configPath}
	m.configured = cfg.Monitor.Channels
	m.agents.names = slices.Clone(cfg.Monitor.Terminals)
	m.management = cfg.Monitor.AllowManagement
	m.rdpEnabled = cfg.RDP
	m.autoRegister, m.explicitScope = cfg.AutoRegister, cfg.Monitor.Channels != nil
	m.labels = cfg.Monitor.Labels
	m.databaseLabels = cfg.Monitor.DatabaseLabels
	if m.usePassword {
		m.password = parseMonitorPassword(cfg.Monitor.PasswordHash)
	}
	m.history = openHistory(filepath.Join(dir, "calls.sqlite3"), scope, defaultLimits)
	m.history.localDebug.Store(!m.explicitScope && cfg.debugPort != 0)
	return m, nil
}
func (m *proxyMonitor) close() {
	m.history.close()
}
func (m *proxyMonitor) login(w http.ResponseWriter, r *http.Request) {
	if !m.usePassword || r.Method != "POST" || r.Header.Get("Origin") != "http://"+m.host || r.Header.Get("Content-Type") != "text/plain" {
		w.WriteHeader(403)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMonitorPassword))
	defer clear(data)
	if err != nil || len(data) == 0 {
		w.WriteHeader(400)
		return
	}
	// Bound concurrent Argon2 memory use without blocking authenticated reads.
	if !m.checking.TryLock() {
		w.WriteHeader(429)
		return
	}
	defer m.checking.Unlock()
	if time.Now().Before(m.retryAfter) {
		w.WriteHeader(429)
		return
	}
	if !m.password.matches(data) {
		m.failures++
		if m.failures >= 5 {
			m.retryAfter = time.Now().Add(5 * time.Second)
		}
		w.WriteHeader(403)
		return
	}
	m.failures = 0
	m.auth.Lock()
	token := rand.Text()
	m.token = token
	clear(m.previews)
	m.expires = time.Now().Add(8 * time.Hour)
	m.auth.Unlock()
	writeJSON(w, 200, object{"token": token})
}
func (m *proxyMonitor) authorized(r *http.Request) bool {
	m.auth.Lock()
	defer m.auth.Unlock()
	return m.authorizedLocked(r)
}
func (m *proxyMonitor) authorizedLocked(r *http.Request) bool {
	if !m.usePassword {
		return true
	}
	return m.token != "" && time.Now().Before(m.expires) && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+m.token)) == 1
}
func (m *proxyMonitor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	site := r.Header.Get("Sec-Fetch-Site")
	if o := r.Header.Get("Origin"); r.Host != m.host || len(r.Header.Values("Origin")) > 1 || o != "" && o != "http://"+m.host || (site != "" && site != "none" && site != "same-origin") {
		w.WriteHeader(403)
		return
	}
	if r.URL.Path == "/ui/pair" {
		m.managePair(w, r)
		return
	}
	if r.URL.Path == "/ui/agent/summary" || r.URL.Path == "/ui/agent/feedback" {
		m.agentReport(w, r)
		return
	}
	if r.URL.Path == "/ui/reset" || r.URL.Path == "/ui/delete" || r.URL.Path == "/ui/reconcile" || r.URL.Path == "/ui/rebind" || r.URL.Path == "/ui/cancel-rebind" {
		m.manage(w, r, strings.TrimPrefix(r.URL.Path, "/ui/"))
		return
	}
	if r.Method != "GET" && r.URL.Path != "/ui/login" {
		w.WriteHeader(405)
		return
	}
	switch r.URL.Path {
	case "/ui", "/ui/", "/ui/app.js", "/ui/app.css":
		name := filepath.Base(r.URL.Path)
		if name == "ui" {
			name = "index.html"
		}
		data, err := monitorUI.ReadFile("monitor/" + name)
		if err != nil {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", map[string]string{"app.css": "text/css", "app.js": "text/javascript", "index.html": "text/html; charset=utf-8"}[name])
		w.Write(data)
		return
	}
	if m.usePassword && m.password == nil {
		w.Header().Set("X-Monitor-Error", "password-unavailable")
		w.WriteHeader(503)
		return
	}
	if r.URL.Path == "/ui/login" {
		m.login(w, r)
		return
	}
	if m.usePassword && !m.authorized(r) {
		w.WriteHeader(401)
		return
	}
	q := r.URL.Query()
	if r.URL.Path == "/ui/terminals" {
		m.terminalHistory(w, q)
		return
	}
	if name := q.Get("terminal"); name != "" && r.URL.Path == "/ui/channels" {
		rows := m.terminalSnapshots(name)
		if len(rows) != 1 || q.Has("channel") {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, object{"terminals": rows, "now": time.Now().UTC()})
		return
	}
	if name := q.Get("channel"); name != "" {
		_, visible := m.visible()[name]
		if callHistoryPath(r.URL.Path) {
			_, visible = m.history.historySource(name)
		}
		if !visible {
			w.WriteHeader(404)
			return
		}
	}
	if r.URL.Path == "/ui/channels" || r.URL.Path == "/ui/settings" {
		settings := r.URL.Path == "/ui/settings"
		now := time.Now()
		visible := make(map[string]channelInfo)
		rows := []object{}
		groups := make(map[string]int)
		for name, c := range m.visible() {
			if !settings && q.Get("channel") != "" && q.Get("channel") != name {
				continue
			}
			if c.obsolete {
				visible[name] = c
				if !settings {
					rows = append(rows, object{"name": name, "info": c, "signal": "obsolete", "admission": "blocked", "reason": "channel_obsolete", "can_dispatch": false, "session_count": 0})
				}
				continue
			}
			if c.dvc != nil {
				visible[name] = c
				if !settings {
					row := c.dvc.monitorSnapshot(q.Get("channel") == name)
					if m.canManage() {
						c.dvc.mu.Lock()
						if a := m.actions["reset"]; a.dvcResetLocked != nil && a.dvcVersionLocked != nil {
							_, row["can_reset"] = a.dvcVersionLocked(c.dvc)
						}
						if m.actions["reconcile"].dvcReviewLocked != nil && row["link"] == "offline" && c.dvc.active == nil && dvcUUID(c.dvc.reviewableLocked()) {
							row["can_reconcile"] = true
						}
						c.dvc.mu.Unlock()
					}
					m.groupDatabase(row, c.dvc.db, groups)
					row["name"], row["info"], row["last"] = name, c, m.history.last(name)
					rows = append(rows, row)
				}
				continue
			}
			var state object
			l := m.lookup(name)
			if !settings && l != nil {
				state = l.status()
			}
			row := channelView(name, c, state)
			if l != nil && !l.describeRegistration(row, now) {
				if !m.dvc.offlineRefusal(name, now) {
					continue
				}
				row = object{"name": name, "info": c, "signal": "stale", "can_dispatch": false, "session_count": 0}
			}
			visible[name] = row["info"].(channelInfo)
			if settings {
				continue
			}
			if l != nil && q.Get("channel") != "" {
				l.connectionInfo(row, now, "forms")
			}
			id, _ := row["database_id"].(string)
			m.groupDatabase(row, id, groups)
			if l != nil && m.canManage() {
				if row["dynamic"] == true {
					row["delete_reason"] = "dynamic"
				}
				for _, action := range []string{"reset", "delete"} {
					if m.actions[action].available(action, l) {
						if action == "delete" && m.removal != nil {
							l.mutex.Lock()
							reason := m.removal.reasonLocked(l)
							l.mutex.Unlock()
							if reason != "" {
								row["delete_reason"] = reason
								continue
							}
						}
						row["can_"+action] = true
					}
				}
			}
			row["last"] = m.history.last(name)
			rows = append(rows, row)
		}
		if !settings && m.dvc != nil {
			m.dvc.describeRefusals(rows, now)
		}
		policy := object{"auto_register": m.autoRegister, "visibility": "automatic"}
		if m.rdpEnabled {
			policy["rdp_monitor"] = true
		}
		if m.explicitScope {
			policy["visibility"] = "allowlist"
			count := len(m.channels)
			if m.configured != nil {
				count = len(m.configured)
			}
			policy["allowlist_count"] = count
			if count == 0 {
				policy["visibility"] = "empty"
			}
		}
		if settings {
			writeJSON(w, 200, object{"path": m.configPath, "name": filepath.Base(m.configPath),
				"policy": policy, "visible_count": len(visible),
				"monitor": object{"enabled": true, "use_password": m.usePassword, "allow_management": m.management, "channels": visible}})
			return
		}
		out := object{"channels": rows, "version": proxyVersion, "now": now.UTC(), "gap": m.history.gapTime(), "policy": policy}
		if m.agentHub != nil {
			out["pairing"] = true
		}
		if q.Get("channel") == "" {
			if terminals := m.terminalSnapshots(""); len(terminals) > 0 {
				out["terminals"] = terminals
			}
		}
		m.addJournalViews(out, rows, now)
		if epfVersion.MatchString(proxyBuild) {
			out["build"] = proxyBuild
		}
		writeJSON(w, 200, out)
		return
	}
	result, status := m.history.read(r.Context(), r.URL.Path, q)
	if status == http.StatusOK && (r.URL.Path == "/ui/log" || r.URL.Path == "/ui/stats") &&
		q.Get("channel") == "" && q.Get("project") == "" && len(m.terminalSnapshots("")) > 0 {
		result["terminal_history"] = true
	}
	if status == http.StatusOK && r.URL.Path == "/ui/call" {
		call := result["call"].(callRecord)
		if route := m.visible()[call.Channel].dvc; route != nil {
			result["channel_status"] = route.monitorView()
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(result)
}

var epfVersion = regexp.MustCompile(`^[0-9]{2,4}\.[A-Z0-9]{1,6}\.[A-Z0-9]{1,6}(\.[0-9]{1,6})?$`)

// Only project scalar diagnostics. A file receipt is not a heartbeat.
func channelView(name string, c channelInfo, s object) object {
	row := object{"name": name, "info": c, "signal": "unknown", "lastSeen": s["last_seen_at"], "queue": s["queued_count"], "waiting": s["awaiting_result_count"], "admission": s["admission"], "generation": s["generation"]}
	for _, k := range []string{"oldest_queued_seconds", "oldest_awaiting_result_seconds"} {
		if seconds, ok := s[k].(float64); ok && seconds >= 0 {
			row[k] = int64(seconds)
		}
	}
	if rec, ok := s["recovery"].(object); ok {
		row["reason"] = rec["reason"]
		row["action"] = rec["next_action"]
	}
	if conn, ok := s["connection"].(object); ok {
		if v, ok := conn["platform_version"].(string); ok && versionPattern.MatchString(v) {
			row["platform"] = v
		}
	}
	if c.Connection == "http" {
		if s["readiness"] == "ready" {
			row["signal"] = "ready"
		} else if s["readiness"] == "disconnected" {
			row["signal"] = "stale"
		} else if s["last_seen_at"] != nil {
			row["signal"] = "contact"
		}
	}
	if v, ok := s["epf_version"].(string); ok && epfVersion.MatchString(v) {
		row["epf"] = v
	}
	for _, k := range []string{"session_count", "clock_offset_ms", "latency_ms"} {
		if n, ok := s[k].(int); ok {
			row[k] = n
		}
	}
	if s["readiness"] == "stale" {
		row["signal"] = "stale"
	}
	if n, ok := s["session_count"].(int); ok && n > 1 {
		row["signal"] = "duplicate"
	}
	if active, ok := s["active"].(object); ok {
		row["stage"] = active["stage"]
	}
	return row
}
