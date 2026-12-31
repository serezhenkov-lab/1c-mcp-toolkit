package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// DVC has its own protected MCP handlers. A legacy poll, host or file
// registration must never obtain a pointer to a DVC queue or journal.
type dvcHub struct {
	blockedRebind   map[string]bool
	previous        map[string][]string
	retiredBindings map[string]bool
	rebound         map[string]bool
	reservations    map[string]rebindVersion
	refusals        map[string]dvcDenial // local profile only, protected by router
	agentStream     agentReceiver
	debugConfig     map[string]dvcDebugConfig
	profiles        *profileStore
	discovery       []string // immutable MCP scope, independent of monitor visibility
	removed         map[string]bool
	owners          *channelOwners
	monitor         *proxyMonitor
	router          *sync.Mutex
	lanes           map[string]*lane
	registry        *channelRegistry
	index           map[string]*definition
	routes          map[string]*dvcRoute
	proxy, root     string
	j               *journal
	memory          atomic.Int64
}
type dvcRoute struct {
	priorKeys              []string
	revoked                atomic.Bool
	protectedOnly          bool
	reviewID               string
	revision               uint64
	resetting              bool
	token                  string
	h                      *dvcHub
	name                   string
	binding, principal, db string
	handler, localHandler  http.Handler
	sse                    sync.Map        // SSE sessions for this protected binding only
	publication            toolPublication // protected by mu
	legacyPublication      toolPublication // immutable, also used before Ready and after disconnect
	mu                     sync.Mutex
	active                 *dvcSession
	ready                  bool
	occupied               atomic.Bool
	retryLookup            atomic.Bool
	reason                 string
	stage                  string
	seen                   time.Time
	lastConnection         lastConnection
}
type dvcSession struct {
	journal       *debugQueue
	challenge     string
	location      string // v2 address admitted with this exact form
	plugin        pluginTag
	debug         *dvcDebugger
	recovery      bool
	closeAck      bool
	reviewedKey   *dvcKey
	ackID         string
	shortResult   bool
	released      bool // only the session loop may release its lease
	lease         *formLease
	monitorFields object
	formSeen      time.Time // protected by route.mu, never advanced by native keepalives
	registered    time.Time
	route         *dvcRoute
	w             *dvcWire
	gen           string
	tools         []string
	directCode    bool              // immutable before attach, independent of form reads
	formServer    *toolRegistration // installed on the first Ready, protected by route.mu
	submit        chan *dvcCall
	stopped       chan struct{}
	current       *dvcCall
	failure       string
}
type dvcHello struct {
	Proof     string    `json:"rebind,omitempty"`
	Minor     *int      `json:"minor"`
	Caps      []string  `json:"caps"`
	Required  []string  `json:"required"`
	Tools     []string  `json:"tools"`
	Limits    dvcLimits `json:"limits"`
	Binding   string    `json:"binding_id"`
	Principal string    `json:"principal_id"`
	DB        string    `json:"database_id"`
	Channel   string    `json:"channel"`
	Session   string    `json:"session"`
	Instance  string    `json:"instance"`
	Attempt   string    `json:"attempt"`
	Resume    *bool     `json:"resume"`
}
type dvcKey struct {
	Operation string `json:"operation_id"`
	Delivery  string `json:"delivery_id"`
	Origin    string `json:"origin"`
	FP        string `json:"fp"`
}
type dvcMessage struct {
	Generation string `json:"generation"`
	dvcKey
	Binding string          `json:"binding_id"`
	Proxy   string          `json:"proxy_id"`
	Pending *dvcKey         `json:"pending"`
	Digest  string          `json:"digest"`
	Body    json.RawMessage `json:"body"`
	State   string          `json:"state"`
	Nonce   string          `json:"nonce"`
	Code    string          `json:"code"`
}
type dvcCall struct {
	internalRead  bool
	deadline      time.Time
	key           dvcKey
	request, tool string
	command       []byte
	reserved      chan string
	done          chan object
	ctx           context.Context
}

var dvcCaps = []string{"binding", "journal", "resume", "approval"}
var dvcName = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")

// This capability is optional on both sides. A new component offers the
// additional form reads only when the 1C handler also supports them.
const dvcFormReadsCap = "form_reads_v1"
const dvcDirectCodeCap = "direct_code_v1"

// Unlike the read bundle each control is independently optional. The
// capability also commits both endpoints to the v1 admission/receipt rules.
var dvcControls = []string{"set_approval_mode", "restart_1c_session", "close_1c_session"}

func dvcExit(name string) bool {
	return name == "restart_1c_session" || name == "close_1c_session"
}

func validDVCMode(mode any) bool {
	return mode == "ask" || mode == "deny" || mode == "session_allow"
}

var dvcFormReads = []string{
	"get_event_log", "get_object_by_link", "get_link_of_object", "find_references_to_object",
	"get_access_rights", "get_bsl_syntax_help", "get_screenshot",
}

// Keep the v1 set intact for older peers. Each diagnostic requires a
// separate capability from the connected form and a local schema.
var dvcDiagnostics = []string{
	"inspect_document", "compare_objects", "analyze_query",
	"get_background_jobs", "explain_access", "inspect_form",
}

var dvcExtendedReads = slices.Concat(dvcFormReads, dvcDiagnostics)

func dvcReadTool(name string) bool {
	return name == "execute_query" || name == "get_metadata" || slices.Contains(dvcExtendedReads, name)
}

func dvcUUID(v string) bool { return canonical(v) && v != uuid.Nil.String() }
func (m *dvcHello) negotiate(index map[string]*definition) string {
	if m.Proof != "" && (!dvcUUID(m.Proof) || !slices.Contains(m.Caps, rebindCap)) {
		return "protocol_error"
	}
	if m.Minor == nil || *m.Minor != 0 {
		return "incompatible_version"
	}
	if _, valid := parseIdentity(m.DB); !validChannel.MatchString(m.Channel) || !valid || m.Resume == nil {
		return "access_denied"
	}
	for _, v := range []string{m.Binding, m.Principal, m.Instance, m.Session, m.Attempt} {
		if !dvcUUID(v) {
			return "access_denied"
		}
	}
	for _, list := range [][]string{m.Caps, m.Required, m.Tools} {
		if len(list) == 0 || len(list) > 32 {
			return "protocol_error"
		}
		for i, v := range list {
			if !dvcName.MatchString(v) || slices.Contains(list[:i], v) {
				return "protocol_error"
			}
		}
	}
	for _, v := range dvcCaps {
		if !slices.Contains(m.Caps, v) {
			return "missing_capability"
		}
	}
	for _, v := range m.Required {
		if !slices.Contains(dvcCaps, v) {
			return "missing_capability"
		}
	}
	if !m.Limits.negotiate() {
		return "limits_mismatch"
	}
	// The native peer validates the complete v1 list when it offers it.
	// Fall back to the legacy set if this build lacks a required schema.
	extended := slices.Contains(m.Caps, dvcFormReadsCap) &&
		!slices.ContainsFunc(dvcFormReads, func(name string) bool { return index[name] == nil })
	m.Tools = slices.DeleteFunc(m.Tools, func(v string) bool {
		if slices.Contains(dvcDiagnostics, v) {
			return !extended || !slices.Contains(m.Caps, "diag_"+v) || index[v] == nil || index[v].Scope != "diagnostic"
		}
		return v != "execute_query" && v != "get_metadata" && v != "execute_code" && !(extended && slices.Contains(dvcFormReads, v)) &&
			!(slices.Contains(dvcControls, v) && slices.Contains(m.Caps, v+"_v1") && index[v] != nil &&
				(!dvcExit(v) || slices.Contains(m.Caps, "close_ack") && slices.Contains(m.Caps, "recovery_v1")))
	})
	if len(m.Tools) == 0 {
		return "tool_unavailable"
	}
	return ""
}

const dvcSchema = `
 CREATE TABLE IF NOT EXISTS dvc_profile(singleton INTEGER PRIMARY KEY CHECK(singleton=1),id TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS dvc_binding(
  name TEXT PRIMARY KEY COLLATE NOCASE,binding TEXT UNIQUE NOT NULL,principal TEXT NOT NULL,
  db TEXT NOT NULL,generation TEXT NOT NULL,bound INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS dvc_link(
 binding TEXT PRIMARY KEY, version INTEGER NOT NULL, store_id TEXT NOT NULL, profile TEXT NOT NULL,
 name TEXT NOT NULL, principal TEXT NOT NULL, db TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS dvc_delivery(
  operation TEXT PRIMARY KEY, binding TEXT NOT NULL, delivery TEXT NOT NULL UNIQUE,
  origin TEXT NOT NULL, digest TEXT);
 CREATE UNIQUE INDEX IF NOT EXISTS dvc_one_pending ON dvc_delivery(binding) WHERE digest IS NULL;`

// Disabling the listener must not let a legacy transport claim a DVC name.
// Read only names, without starting DVC or mutating its recovery state.
func (cfg *settings) reserveDormantDVC() error {
	if cfg.RDP {
		return nil
	}
	path, err := filepath.Abs(filepath.Join(filepath.Dir(cfg.journal), "rdp", "operations.sqlite3"))
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	u := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(path), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.Query("SELECT name FROM dvc_binding")
	if err != nil {
		return fmt.Errorf("cannot verify reserved DVC names: %w", err)
	}
	defer rows.Close()
	cfg.dormantDVC = make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		cfg.dormantDVC[strings.ToLower(name)] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range append(slices.Clone(cfg.Channels), cfg.httpChannel) {
		if cfg.dormantDVC[strings.ToLower(name)] {
			return errors.New("channel reserved by disabled DVC profile")
		}
	}
	return nil
}

func openDVC(cfg settings, router *sync.Mutex, lanes map[string]*lane, r *channelRegistry, index map[string]*definition) (*dvcHub, error) {
	root := filepath.Join(filepath.Dir(cfg.journal), "rdp")
	if err := privateMonitorDir(root); err != nil {
		return nil, err
	}
	j, err := openJournal(filepath.Join(root, "operations.sqlite3"))
	if err != nil {
		return nil, err
	}
	j.interval = time.Duration(cfg.JournalCleanupInterval)
	j.dvc = true
	h := &dvcHub{discovery: slices.Clone(cfg.DiscoveryChannels), router: router, lanes: lanes, registry: r, index: index, routes: map[string]*dvcRoute{}, j: j}
	h.debugConfig, h.profiles = cfg.DebugDVCChannels, cfg.fileProfiles
	h.removed = cfg.removedChannels
	if r != nil {
		h.owners = &r.owners
	} else {
		h.owners = &channelOwners{}
	}
	if err = h.load(root); err != nil {
		j.close()
		return nil, err
	}
	return h, nil
}
func (h *dvcHub) load(root string) error {
	var err error
	h.root = root
	db := h.j.db
	if _, err := db.Exec(databaseSchema); err != nil {
		return err
	}
	if _, err = db.Exec(dvcSchema + dvcReviewSchema + rebindSchema); err != nil {
		return err
	}
	// A pending delivery can predate the reserve column. Do not infer
	// anything about its key or negotiated features from its spelling.
	if _, err = db.Exec("UPDATE operations SET reserve_bytes=? WHERE reserve_bytes=0 AND id IN (SELECT operation FROM dvc_delivery WHERE digest IS NULL)", resultLimit); err != nil {
		return err
	}
	if _, err = db.Exec("INSERT OR IGNORE INTO dvc_profile VALUES(1,?)", uuid.NewString()); err != nil {
		return err
	}
	if err = db.QueryRow("SELECT id FROM dvc_profile WHERE singleton=1").Scan(&h.proxy); err != nil || !dvcUUID(h.proxy) {
		return errors.New("invalid DVC profile")
	}
	if h.registry != nil {
		h.registry.mu.Lock()
		defer h.registry.mu.Unlock()
	}
	h.router.Lock()
	defer h.router.Unlock()
	storeID := ""
	if h.registry != nil {
		storeID = h.registry.storeID
	}
	if err := h.loadRebindings(); err != nil {
		return err
	}
	rows, err := db.Query(`SELECT b.name,b.binding,b.principal,b.db,b.bound, EXISTS(SELECT 1 FROM dvc_delivery d WHERE d.binding=b.binding AND d.digest IS NULL), l.binding IS NOT NULL,
 COALESCE(l.version=1 AND l.store_id=? AND l.profile=? AND l.name=b.name COLLATE BINARY
 AND l.principal=b.principal AND l.db=b.db,0) FROM dvc_binding b LEFT JOIN dvc_link l ON l.binding=b.binding`, storeID, h.proxy)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var m dvcHello
		var bound, pending, linked, matches bool
		if err = rows.Scan(&m.Channel, &m.Binding, &m.Principal, &m.DB, &bound, &pending, &linked, &matches); err != nil {
			return err
		}
		if !validChannel.MatchString(m.Channel) {
			return errors.New("invalid or conflicting DVC channel")
		}
		if h.removed[strings.ToLower(m.Channel)] || h.registry.disabled(m.Channel) {
			continue
		}
		if h.registry != nil {
			e, stored := h.registry.endpoints[strings.ToLower(m.Channel)]
			if stored && e != (storedEndpoint{m.Channel, m.DB, h.proxy, m.Binding, m.Principal}) {
				h.registry.deactivate(e.name)
				continue
			}
		}
		if !databaseID.MatchString(m.DB) || !dvcUUID(m.Binding) || !dvcUUID(m.Principal) {
			if h.registry == nil {
				return errors.New("invalid DVC identity")
			}
			h.registry.deactivate(m.Channel)
			continue
		}
		// A new binding and its intent commit together. Only the original
		// local store can finish a confirmed but interrupted handshake.
		conflict := h.conflict(m.Channel)
		if h.registry != nil {
			if linked && !matches {
				h.registry.deactivate(m.Channel)
				continue
			}
			if b, ok := h.registry.bindings[strings.ToLower(m.Channel)]; ok && (b.name != m.Channel || b.database != "" && b.database != m.DB) {
				h.registry.deactivate(m.Channel)
				continue
			}
			if bound && (matches || !conflict) {
				candidate := &dvcRoute{h: h, name: m.Channel, db: m.DB, binding: m.Binding, principal: m.Principal}
				if !candidate.matchesEndpoint() && !candidate.confirmEndpoint() {
					return errors.New("cannot restore confirmed channel")
				}
			}
		}
		if conflict && !matches {
			if h.registry == nil {
				return errors.New("invalid or conflicting DVC channel")
			}
			b := h.registry.bindings[strings.ToLower(m.Channel)]
			candidate := &dvcRoute{h: h, name: m.Channel, db: m.DB, binding: m.Binding, principal: m.Principal}
			if b.name != m.Channel || b.database != "" && b.database != m.DB || !candidate.matchesEndpoint() {
				h.registry.deactivate(m.Channel)
				continue
			}
		}
		route, err := h.install(m, "")
		if err != nil {
			return err
		}
		if pending {
			route.reason = "reconciliation_required"
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range h.routes {
		if err := r.refreshReviewLocked(); err != nil {
			return err
		}
	}
	if h.registry != nil {
		for key, e := range h.registry.endpoints {
			if h.routes[key] == nil && !h.registry.disabled(e.name) {
				h.registry.deactivate(e.name)
			}
		}
		h.registry.j.cross = &channelOperations{hub: h}
		h.registry.dvc = h
	}
	return nil
}
func (h *dvcHub) conflict(name string) bool {
	if h.registry != nil {
		if _, ok := h.registry.bindings[strings.ToLower(name)]; ok {
			return true
		}
	}
	for key := range h.lanes {
		if strings.EqualFold(name, key) {
			return true
		}
	}
	return false
}
func (h *dvcHub) install(m dvcHello, generation string) (*dvcRoute, error) {
	token, err := dvcLocalToken(h.root, h.proxy, m.Binding)
	if err != nil {
		return nil, err
	}
	if generation != "" {
		tx, err := h.j.db.Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if _, err := tx.Exec("INSERT INTO dvc_binding(name,binding,principal,db,generation) VALUES(?,?,?,?,?)", m.Channel, m.Binding, m.Principal, m.DB, generation); err != nil {
			return nil, err
		}
		if h.registry != nil {
			if _, err = tx.Exec("INSERT INTO dvc_link(binding,version,store_id,profile,name,principal,db) VALUES(?,1,?,?,?,?,?)", m.Binding, h.registry.storeID, h.proxy, m.Channel, m.Principal, m.DB); err != nil {
				return nil, err
			}
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
	}
	r := &dvcRoute{h: h, name: m.Channel, binding: m.Binding, principal: m.Principal, db: m.DB, reason: "consumer_unavailable", stage: "offline"}
	r.protectedOnly = h.rebound[m.Binding]
	r.priorKeys = h.previous[m.Binding]
	r.token = token
	r.handler = r.mcpHandler()
	if h.registry != nil {
		r.localHandler = r.authenticatedLocalHandler()
	}
	h.routes[strings.ToLower(m.Channel)] = r
	if h.monitor != nil {
		h.monitor.includeDVC(r)
	}
	return r, nil
}

func (r *dvcRoute) authorized(header http.Header) bool {
	return !r.revoked.Load() && len(header.Values("Authorization")) == 1 && subtle.ConstantTimeCompare([]byte(header.Get("Authorization")), []byte("Bearer "+r.token)) == 1
}

func (h *dvcHub) route(name string, w http.ResponseWriter, req *http.Request) bool {
	// On the monitor endpoints "channel" is a filter, not an MCP route.
	// Leave authorization and visibility to proxyMonitor, including login.
	if req.URL.Path == "/ui" || strings.HasPrefix(req.URL.Path, "/ui/") {
		return false
	}
	message := req.Method == "POST" && (req.URL.Path == "/mcp" || req.URL.Path == "/mcp/message") && req.URL.Query().Get("sessionid") != ""
	authorized := func(candidate *dvcRoute) bool {
		return candidate.authorized(req.Header)
	}
	h.router.Lock()
	r := h.routes[strings.ToLower(name)]
	// SDK SSE message URLs replace the original query. Each protected
	// binding has a separate SSE session store, selected by its own key.
	if message && !req.URL.Query().Has("channel") {
		for _, candidate := range h.routes {
			if authorized(candidate) {
				r, name = candidate, candidate.name
				break
			}
		}
	}
	h.router.Unlock()
	if r == nil {
		return false
	}
	if h.registry != nil && r.name == name {
		if h.owners.localActive(name) {
			if len(req.Header.Values("Authorization")) == 0 && !r.protectedOnly || req.URL.Path != "/mcp" && !message {
				return false
			}
			if !authorized(r) || !r.credentialValid() || !r.matchesEndpointContext(req.Context()) {
				http.NotFound(w, req)
				return true
			}
			r.localHandler.ServeHTTP(w, req)
			return true
		}
		if req.URL.Path == "/1c/result" && req.Method == "POST" && canonical(req.Header.Get("X-Toolkit-Lease")) {
			// The local handler validates the original lease, including after restart.
			return false
		}
		if req.URL.Path == "/1c/poll" && req.Method == "GET" && canonical(req.Header.Get("X-Toolkit-Instance")) && canonical(req.Header.Get("X-Toolkit-Attempt")) {
			return false
		}
	}
	if req.URL.Path != "/mcp" && !message || r.name != name || !authorized(r) || !r.credentialValid() {
		http.NotFound(w, req)
		return true
	}
	r.handler.ServeHTTP(w, req)
	return true
}

func (r *dvcRoute) credentialValid() bool {
	if r.revoked.Load() {
		return false
	}
	path := filepath.Join(r.h.root, "mcp-"+r.h.proxy+"-"+r.binding+".token")
	if plain(path, false) != nil {
		return false
	}
	data, err := os.ReadFile(path)
	return err == nil && subtle.ConstantTimeCompare(data, []byte(r.token)) == 1
}

// Lock ordering matches channelRegistry.attach. Only applyRebind may
// replace an offline entry after checking both explicit confirmations.
func (h *dvcHub) attach(m dvcHello, s *dvcSession) string {
	id, ok := parseIdentity(m.DB)
	if !ok {
		h.rejectHello(m, "protocol_error")
		return "access_denied"
	}
	m.DB = id.id
	s.location = id.location
	if h.registry != nil {
		h.registry.mu.Lock()
		defer h.registry.mu.Unlock()
	}
	h.router.Lock()
	defer h.router.Unlock()
	key := strings.ToLower(m.Channel)
	reject := func(reason, code string) string {
		h.recordRefusal(m, id, s, "registration", reason)
		return code
	}
	if h.removed[key] {
		return reject("channel_obsolete", "access_denied")
	}
	if h.blockedRebind[key] {
		return "storage_unavailable"
	}
	if h.retiredBindings[m.Binding] {
		return reject("peer_mismatch", "access_denied")
	}
	if v, ok := h.reserved(key, time.Now()); ok {
		if why := h.applyRebind(m, id, s, v); why != "" {
			return why
		}
	} else if m.Proof != "" {
		return "access_denied"
	}
	r := h.routes[key]
	admit := func() string {
		if why := h.endpointRefusal(m); why != "" {
			return why
		}
		db := h.j.db
		existing := r != nil
		if reg := h.registry; reg != nil {
			existing = existing || reg.bindings[strings.ToLower(m.Channel)].database != ""
			return reg.admitDatabase(id, existing)
		}
		return id.admit(db, existing)
	}
	if r == nil {
		if *m.Resume {
			return reject("peer_mismatch", "access_denied")
		}
		if len(h.routes) >= maxBindings {
			return reject("registration_limit", "access_denied")
		}
		for _, existing := range h.routes {
			if existing.binding == m.Binding {
				return reject("binding_conflict", "access_denied")
			}
		}
		if why := admit(); why != "" {
			return reject(why, "access_denied")
		}
		var err error
		r, err = h.install(m, s.gen)
		if err != nil {
			return reject("storage_unavailable", "storage_unavailable")
		}
	} else if r.name != m.Channel {
		return reject("channel_conflict", "access_denied")
	} else if r.db != m.DB {
		return reject("database_mismatch", "access_denied")
	} else if r.binding != m.Binding || r.principal != m.Principal {
		return reject("peer_mismatch", "access_denied")
	} else if why := admit(); why != "" {
		return reject(why, "access_denied")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active != nil {
		return reject("channel_busy", "channel_busy")
	}
	lease, reason := h.owners.reserveAttempt(channelBinding{name: m.Channel, database: m.DB, dynamic: true}, routeDVC, m.Instance, m.Attempt, *m.Resume)
	if reason != "" {
		return reject(reason, "access_denied")
	}
	res, err := h.j.db.Exec("UPDATE dvc_binding SET generation=? WHERE binding=? AND (bound=0 OR ?)", s.gen, m.Binding, *m.Resume)
	if requireTransition(res, err) != nil {
		lease.rollback()
		if err != nil {
			return reject("storage_unavailable", "access_denied")
		}
		return reject("peer_mismatch", "access_denied")
	}
	delete(h.refusals, key)
	s.lease = lease
	if h.registry != nil {
		delete(h.registry.servers, m.Channel)
		if local := h.lanes[m.Channel]; local != nil {
			local.mutex.Lock()
			local.parked = true
			local.mutex.Unlock()
		}
		if h.monitor != nil {
			h.monitor.includeDVC(r)
		}
	}
	r.active = s
	r.revision++
	r.resetting = false
	r.stage, r.seen = "syncing", time.Now()
	s.registered = r.seen
	r.reason = "syncing"
	r.ready = false
	s.route = r
	return ""
}
func (s *dvcSession) release() {
	if s.released {
		return
	}
	s.released = true
	r := s.route
	if s.current != nil {
		lost := callEvent{Stage: "delivery_unknown"}
		if r.h.j.abandon(s.current.key.Operation, "reconciling") != nil {
			s.failure = "storage_unavailable"
		} else {
			lost.ResultReason = "reconciling"
		}
		s.record(lost)
		if s.failure == "" {
			s.failure = "reconciliation_required"
		}
	}
	r.mu.Lock()
	if r.active == s {
		if s.lease != nil {
			s.lease.rollback()
			s.lease.leave()
			if s.current == nil && s.failure != "reconciliation_required" {
				s.lease.owner.reconciled(s.lease.generation)
			}
		}
		r.lastConnection.remember(r.seen, s.monitorFields, "")
		r.active = nil
		r.resetting = false
		r.ready = false
		r.reason = "consumer_unavailable"
		r.stage = "offline"
		if s.failure != "" {
			r.reason = s.failure
		}
		if r.refreshReviewLocked() != nil {
			r.reason = "storage_unavailable"
		}
		if !slices.Equal(r.publication.Names, r.legacyPublication.Names) {
			r.publication = r.legacyPublication
			r.publishLocked(false)
		}
	}
	close(s.stopped)
	r.mu.Unlock()
	if s.debug != nil {
		s.debug.close()
	}
}
func dvcFailure(code string) string {
	switch code {
	case "reconciliation_required", "storage_unavailable", "protocol_error", "stale_generation", "access_denied":
		return code
	}
	return "protocol_error"
}

func (s *dvcSession) error(code string) {
	m := object{"code": code}
	if s.route != nil {
		s.failure = dvcFailure(code)
		m["generation"] = s.gen
	}
	s.w.send(dError, m)
}
func (s *dvcSession) signal(kind byte) error { return s.w.send(kind, object{"generation": s.gen}) }

func (h *dvcHub) serve(ctx context.Context, p dvcStream) {
	tag, _ := ctx.Value(pluginKey{}).(pluginTag)
	// Only the authenticated plugin can provide this tag. Neither a form
	// nor an agent may choose a tag in a remote frame.
	if tag != (pluginTag{}) {
		stream := splitDVC(ctx, p, tag, h.agentStream)
		if stream == nil {
			return
		}
		p = stream
	}
	w := &dvcWire{pipe: p, lim: dvcMax, memory: &h.memory}
	s := &dvcSession{w: w, plugin: tag, gen: uuid.NewString(), submit: make(chan *dvcCall), stopped: make(chan struct{})}
	until := time.Now().Add(10 * time.Second)
	kind, raw, err := w.read(until)
	var m dvcHello
	if err != nil || kind != dHello || !dvcShape(kind, raw) || dvcDecode(raw, &m) != nil {
		if err == nil && kind == dHello && json.Unmarshal(raw, &m) == nil {
			h.rejectHello(m, "protocol_error")
		}
		s.error("protocol_error")
		return
	}
	if why := m.negotiate(h.index); why != "" {
		h.rejectHello(m, why)
		s.error(why)
		return
	}
	s.tools = m.Tools
	// A legacy peer also offers execute_code on the wire for operations.
	// Its presence alone does not opt in to the synchronous MCP entry.
	s.directCode = slices.Contains(m.Caps, dvcDirectCodeCap) && slices.Contains(s.tools, "execute_code") && h.index["execute_code"] != nil
	if why := h.attach(m, s); why != "" {
		if s.challenge != "" {
			s.w.send(dError, object{"code": why, "rebind": s.challenge})
		} else {
			s.error(why)
		}
		return
	}
	defer s.release()
	caps := dvcCaps
	detailsAllowed := slices.Contains(m.Caps, "monitor_details") && h.monitor != nil && h.monitor.visible()[m.Channel].dvc == s.route
	versionsOnly := !detailsAllowed && slices.Contains(m.Caps, "status_version_v1")
	if detailsAllowed {
		caps = append(slices.Clone(dvcCaps), "monitor_details")
	} else if versionsOnly {
		caps = append(slices.Clone(dvcCaps), "status_version_v1")
	}
	s.closeAck = slices.Contains(m.Caps, "close_ack")
	if s.closeAck {
		caps = append(slices.Clone(caps), "close_ack")
	}
	s.shortResult = slices.Contains(m.Caps, "short_result_v1")
	if s.shortResult {
		caps = append(slices.Clone(caps), "short_result_v1")
	}
	s.recovery = slices.Contains(m.Caps, "recovery_v1")
	if s.recovery {
		caps = append(slices.Clone(caps), "recovery_v1")
	}
	if slices.ContainsFunc(s.tools, func(name string) bool { return slices.Contains(dvcFormReads, name) }) {
		caps = append(slices.Clone(caps), dvcFormReadsCap)
	}
	if s.directCode {
		caps = append(slices.Clone(caps), dvcDirectCodeCap)
	}
	for _, name := range dvcControls {
		if slices.Contains(s.tools, name) {
			caps = append(slices.Clone(caps), name+"_v1")
		}
	}
	debugConfig, allowDebug := h.debugConfig[m.Channel]
	allowDebug = allowDebug && debugConfig.DatabaseID == s.route.db && debugConfig.Binding == m.Binding && slices.Contains(m.Caps, dvcDebugCap)
	if allowDebug {
		caps = append(slices.Clone(caps), dvcDebugCap)
		if debugConfig.AutoInfobaseID && slices.Contains(m.Caps, dvcDebugAliasCap) {
			caps = append(caps, dvcDebugAliasCap)
		}
		if slices.Contains(m.Caps, debugJournalCap) {
			caps = append(caps, debugJournalCap)
			s.journal = new(debugQueue)
		}
	}
	for _, name := range dvcDiagnostics {
		if slices.Contains(s.tools, name) {
			caps = append(slices.Clone(caps), "diag_"+name)
		}
	}
	if w.send(dWelcome, object{"generation": s.gen, "binding_id": m.Binding, "attempt": m.Attempt, "proxy_id": h.proxy,
		"minor": 0, "caps": caps, "required": dvcCaps, "tools": s.tools, "limits": m.Limits}) != nil {
		return
	}
	w.lim = m.Limits
	kind, raw, err = w.read(until)
	var bound struct {
		dvcMessage
		Details json.RawMessage `json:"details"`
		Debug   json.RawMessage `json:"debug"`
	}
	if err != nil || kind != dBound || !dvcShape(kind, raw) || dvcDecode(raw, &bound) != nil || bound.Binding != m.Binding || bound.Proxy != h.proxy || bound.Generation != s.gen || (!*m.Resume && bound.Pending != nil) {
		s.error("access_denied")
		return
	}
	if bound.Details != nil {
		if !detailsAllowed && !versionsOnly {
			s.error("protocol_error")
			return
		}
		var rawFields object
		if len(bound.Details) <= 3072 && json.Unmarshal(bound.Details, &rawFields) == nil {
			conn, _ := validatedConnection(rawFields)
			var metadata formDetails
			metadata.update(conn, rawFields)
			view := object{}
			for key, value := range metadata.fields {
				if versionsOnly && key != "platform_version" && key != "release" {
					continue
				}
				view[key] = value
			}
			if build, ok := rawFields["build"].(string); ok && epfVersion.MatchString(build) {
				view["epf_version"] = build
			}
			s.route.mu.Lock()
			s.monitorFields = view
			s.route.mu.Unlock()
		}
	}
	if allowDebug {
		s.debug = s.debugger(debugConfig, bound.Debug)
		w.debugRelay = s.debug != nil
		if s.debug != nil {
			s.debug.aliasSupported = slices.Contains(caps, dvcDebugAliasCap)
		}
	}
	if requireTransition(h.j.db.Exec("UPDATE dvc_binding SET bound=1 WHERE binding=? AND generation=?", m.Binding, s.gen)) != nil || !s.route.confirmEndpoint() {
		s.error("storage_unavailable")
		return
	}
	if h.registry != nil && h.monitor != nil {
		h.registry.mu.Lock()
		h.monitor.includeDVC(s.route)
		h.registry.mu.Unlock()
	}
	if !s.sync(bound.Pending) {
		return
	}
	if !s.lease.commit() {
		s.error("stale_generation")
		return
	}
	s.loop(ctx)
}

func (s *dvcSession) sync(pending *dvcKey) bool {
	var k dvcKey
	db := s.route.h.j.db
	err := db.QueryRow("SELECT operation,delivery,origin,fingerprint FROM dvc_delivery JOIN operations ON operation=id WHERE binding=? AND digest IS NULL", s.route.binding).Scan(&k.Operation, &k.Delivery, &k.Origin, &k.FP)
	// A failed write during the previous disconnect must be recoverable on
	// the same endpoint once SQLite is writable again. No new job exists yet.
	if err == nil && s.route.h.j.abandon(k.Operation, "reconciling") != nil {
		s.error("storage_unavailable")
		return false
	}
	switch {
	case err == sql.ErrNoRows && pending == nil:
		err = db.QueryRow("SELECT o.id,d.delivery,d.origin,o.fingerprint FROM operations o LEFT JOIN dvc_delivery d ON d.operation=o.id AND d.binding=? WHERE o.channel=? AND "+dvcUnknown+" ORDER BY EXISTS(SELECT 1 FROM dvc_review v WHERE v.operation=o.id AND closed_at IS NULL) DESC,o.id LIMIT 1", s.route.binding, s.route.name).Scan(&k.Operation, &k.Delivery, &k.Origin, &k.FP)
		if err == nil && s.reviewed(k) {
			s.reviewedKey = &k
		} else if err != sql.ErrNoRows {
			s.error("reconciliation_required")
			return false
		}
		return s.signal(dSynced) == nil
	case err == nil && pending == nil && s.reviewed(k):
		s.reviewedKey = &k
		return s.signal(dSynced) == nil
	case err == sql.ErrNoRows:
		k = *pending
		// Reopening a retained receipt and pinning it against cleanup are one operation.
		if requireTransition(db.Exec("UPDATE operations SET ack_pending=1 WHERE id=? AND fingerprint=? AND EXISTS(SELECT 1 FROM dvc_delivery WHERE binding=? AND operation=id AND delivery=? AND origin=? AND length(digest)=64)", k.Operation, k.FP, s.route.binding, k.Delivery, k.Origin)) != nil {
			s.error("reconciliation_required")
			return false
		}
	case err != nil || pending != nil && *pending != k:
		s.error("reconciliation_required")
		return false
	}
	s.current = &dvcCall{key: k}
	return s.w.send(dResume, struct {
		Generation string `json:"generation"`
		dvcKey
	}{s.gen, k}) == nil
}

// The event loop is the only writer. Reader exit is joined before the lane
// becomes available for another generation.
func (s *dvcSession) loop(ctx context.Context) {
	inbox := make(chan dvcPacket)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			k, b, e := s.w.read(time.Now().Add(30 * time.Second))
			select {
			case inbox <- dvcPacket{k, b, e}:
			case <-done:
				return
			}
			if e != nil {
				return
			}
		}
	}()
	defer func() { close(done); s.w.pipe.Close(); <-stopped }()
	ping := time.NewTicker(10 * time.Second)
	defer ping.Stop()
	last := time.Now()
	var nonce string
	var next chan *dvcCall
	var debugRequests <-chan debugExchange
	if s.debug != nil {
		debugRequests = s.debug.requests
	}
	var journalTick <-chan time.Time
	if s.debug != nil && s.journal != nil {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		journalTick = ticker.C
	}
	var exitReceipt string
	shutdown := ctx.Done()
	var closing <-chan time.Time
	for {
		select {
		case <-shutdown:
			shutdown = nil
			next = nil
			debugRequests = nil
			journalTick = nil
			s.route.setState("stopping", "stopping")
			if s.signal(dClose) != nil {
				return
			}
			closing = time.After(5 * time.Second)
		case <-closing:
			return
		case <-ping.C:
			if time.Since(last) >= 10*time.Second && nonce == "" {
				nonce = uuid.NewString()
				if s.w.send(dPing, object{"generation": s.gen, "nonce": nonce}) != nil {
					return
				}
			}
		case <-journalTick:
			if batch := s.journal.batch("", 0, 16); len(batch.Events) > 0 {
				if s.w.send(dDebugRequest, object{"generation": s.gen, "journal": batch}) != nil {
					return
				}
			}
		case x := <-debugRequests:
			if !s.debug.forward(x) {
				return
			}
		case c := <-next:
			reason := "timeout"
			if c.ctx.Err() == nil {
				reason = s.reserve(c)
				if reason != "" && c.ctx.Err() != nil {
					reason = "timeout"
					if !time.Now().Before(c.deadline) {
						reason = startExpired
					}
				}
			}
			if c.reserved != nil {
				c.reserved <- reason
			}
			if reason != "" {
				c.done <- dvcRefusal(reason)
				continue
			}
			command, why := s.prepareDispatch(c)
			if why != "" {
				if err := s.cancelUnsent(c, why); err != nil {
					s.current = c
					s.error("reconciliation_required")
					return
				}
				c.done <- failure(why)
				continue
			}
			s.current = c
			next = nil
			s.route.setState("dispatched", "channel_busy")
			s.record(callEvent{Stage: "queued", Operation: c.key.Operation, OperationState: "queued"})
			if s.w.write(dRequest, command) != nil {
				return
			}
			s.record(callEvent{Stage: "dispatched"})
		case packet := <-inbox:
			if packet.err != nil {
				if errors.Is(packet.err, errFragment) || errors.Is(packet.err, errDVCSize) || errors.Is(packet.err, errDVCProtocol) {
					s.error(packet.err.Error())
				}
				return
			}
			if packet.kind == dDebugResponse {
				if s.journal != nil && s.ackJournal(packet.raw) {
					continue
				}
				if s.debug == nil || !s.debug.receive(packet.raw) {
					s.error("protocol_error")
					return
				}
				last = time.Now()
				s.route.contact(last)
				continue
			}
			var m dvcMessage
			if !dvcShape(packet.kind, packet.raw) || dvcDecode(packet.raw, &m) != nil {
				s.error("protocol_error")
				return
			}
			if m.Generation != s.gen {
				s.error("stale_generation")
				return
			}
			last = time.Now()
			s.route.contact(last)
			switch packet.kind {
			case dPing:
				if !dvcUUID(m.Nonce) || s.w.send(dPong, object{"generation": s.gen, "nonce": m.Nonce}) != nil {
					return
				}
			case dPong:
				if nonce == "" || nonce != m.Nonce {
					return
				}
				nonce = ""
			case dReady:
				if closing != nil {
					continue
				}
				if s.current != nil || next != nil {
					s.error("protocol_error")
					return
				}
				if err := s.confirmReady(); err != nil {
					if errors.Is(err, errDVCUnresolved) {
						s.error("reconciliation_required")
					} else {
						s.error("storage_unavailable")
					}
					return
				}
				next = s.submit
				exitReceipt = ""
				s.readyForCalls()
			case dState:
				if s.current == nil || s.current.key != m.dvcKey {
					s.error("reconciliation_required")
					return
				}
				switch m.State {
				case "result_missing":
					if !s.reconcileMissing(m) {
						s.error("reconciliation_required")
						return
					}
				case "accepted": // Acceptance alone does not mean execution.
				case "awaiting_approval", "running":
					seq := 2
					if m.State == "awaiting_approval" {
						seq = 1
					}
					if err := requireTransition(s.route.h.j.db.Exec(
						"UPDATE operations SET state=?,event_seq=?,updated=unixepoch('subsec') WHERE id=? AND state IN ('queued','awaiting_approval','unknown') AND event_seq<? AND (tool='execute_code' OR ?=2)",
						m.State, seq, m.Operation, seq, seq)); err != nil {
						s.error("storage_unavailable")
						return
					}
					s.route.mu.Lock()
					s.formSeen = last
					s.route.mu.Unlock()
					s.route.setState(m.State, "channel_busy")
					s.record(lifecycleEvent(object{"lifecycle_event": m.State}))
				default:
					s.error("reconciliation_required")
					return
				}
			case dResult:
				if s.current == nil || m.dvcKey != s.current.key {
					s.error("reconciliation_required")
					return
				}
				out, err := s.save(m, packet.raw)
				if err != nil {
					s.error("reconciliation_required")
					return
				}
				// A replay from a previous connection, native expiry or rejection
				// is not proof that the current 1C form has responded.
				if m.Origin == s.gen && out["success"] == true {
					s.route.mu.Lock()
					s.formSeen = last
					s.route.mu.Unlock()
				}
				s.record(committedReceipt(out, true))
				s.route.setState("received", "channel_busy")
				// The waiter owns the response after the send and may format
				// its diagnostics immediately, before the ACK is on the wire.
				unknown := out["lifecycle_outcome"] == "unknown"
				if m.Origin == s.gen && dvcExit(s.current.tool) && out["success"] == true {
					exitReceipt = m.Operation
				}
				if s.current.done != nil {
					s.current.done <- out
				}
				s.current = nil
				if s.w.send(dAck, struct {
					Generation string `json:"generation"`
					dvcKey
					Digest string `json:"digest"`
				}{s.gen, m.dvcKey, m.Digest}) != nil {
					s.failure = "reconciliation_required"
					return
				}
				s.ackID = m.Operation
				if unknown {
					if !s.reviewed(m.dvcKey) {
						s.error("reconciliation_required")
						return
					}
					key := m.dvcKey
					s.reviewedKey = &key
				}
				if closing == nil && s.signal(dSynced) != nil {
					return
				}
			case dClosed:
				if closing == nil {
					s.error("protocol_error")
				}
				return
			case dClose:
				// The peer may immediately register using another adapter.
				// Never acknowledge a clean departure before revoking admission.
				if s.current != nil {
					s.error("reconciliation_required")
					return
				}
				// For an accepted exit the component consumes the saved ACK
				// and closes instead of inviting a second dispatch with Ready.
				if exitReceipt != "" && exitReceipt == s.ackID {
					if err := s.confirmReady(); err != nil {
						s.error("reconciliation_required")
						return
					}
				}
				s.release()
				if s.signal(dClosed) != nil || !s.closeAck {
					return
				}
				// EOF makes the mstsc plugin close the virtual channel. Its
				// last Write can still be queued. Let the terminal consume
				// CLOSED and disconnect first, without retaining the lease
				// or dispatching anything else. Bound a silent peer beyond
				// the component's 600 ms close deadline.
				select {
				case <-inbox:
				case <-ctx.Done():
				case <-time.After(time.Second):
				}
				return
			case dError:
				s.failure = dvcFailure(m.Code)
				return
			default:
				s.error("protocol_error")
				return
			}
		}
	}
}
func (r *dvcRoute) setState(stage, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setStateLocked(stage, reason)
}

func (r *dvcRoute) setStateLocked(stage, reason string) {
	if r.resetting {
		return
	}
	r.revision++
	r.stage = stage
	r.ready = reason == ""
	r.reason = reason
}

func (s *dvcSession) reserve(c *dvcCall) string {
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	s.route.mu.Lock()
	if s.route.resetting || s.route.active != s {
		s.route.mu.Unlock()
		return "consumer_unavailable"
	}
	s.route.revision++
	s.route.mu.Unlock()
	if reg := s.route.h.registry; reg != nil && reg.j.cross != nil {
		unlock, why := reg.j.cross.guard(ctx, s.route.name, c.request, reg.j)
		defer unlock()
		if why != "" {
			return why
		}
	}
	tx, err := s.route.h.j.db.BeginTx(ctx, nil)
	if err != nil {
		return "operation_store_unavailable"
	}
	defer tx.Rollback()
	u, err := measure(tx)
	if err != nil {
		return "operation_store_unavailable"
	}
	required := int64(s.w.lim.Result)
	if why := u.admissionReason(required); why != "" {
		signalMaintenance(s.route.h.j.pressure)
		return why
	}
	k := c.key
	key := c.request
	if c.internalRead {
		if !dvcReadTool(c.tool) {
			return "invalid_params"
		}
		if why := readQuota(tx, s.route.name, required); why != "" {
			return why
		}
		key = privateReadKey(k)
	}
	_, err = tx.Exec("INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,short_allowed,reserve_bytes,internal_read) VALUES(?,?,?,?,?,'queued',unixepoch('subsec'),unixepoch('subsec'),?,?,?)",
		k.Operation, s.route.name, key, k.FP, c.tool, s.shortResult, required, c.internalRead)
	if err != nil {
		return "operation_store_unavailable"
	}
	_, err = tx.Exec("INSERT INTO dvc_delivery(operation,binding,delivery,origin) VALUES(?,?,?,?)", k.Operation, s.route.binding, k.Delivery, k.Origin)
	if err != nil || tx.Commit() != nil {
		return "operation_store_unavailable"
	}
	return ""
}

func (s *dvcSession) save(m dvcMessage, raw []byte) (object, error) {
	if len(m.Body) > s.w.lim.Result || len(raw)-len(m.Body) > 4096 || fmt.Sprintf("%x", sha256.Sum256(m.Body)) != m.Digest {
		return nil, errDVCProtocol
	}
	var out object
	if dvcDecode(m.Body, &out) != nil || out["id"] != m.Operation || out["lifecycle_event"] != nil {
		return nil, errDVCProtocol
	}
	if _, ok := out["success"].(bool); !ok {
		return nil, errDVCProtocol
	}
	delete(out, "id")
	tx, err := s.route.h.j.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var digest sql.NullString
	var tool, previous string
	var allowed bool
	if err = tx.QueryRow("SELECT digest,short_allowed,tool,state FROM dvc_delivery JOIN operations ON operation=id WHERE binding=? AND operation=? AND delivery=? AND origin=? AND fingerprint=?", s.route.binding, m.Operation, m.Delivery, m.Origin, m.FP).Scan(&digest, &allowed, &tool, &previous); err != nil {
		return nil, err
	}
	if slices.Contains(dvcControls, tool) && out["success"] == true {
		if previous == "queued" || out["lifecycle_outcome"] != nil {
			return nil, errDVCProtocol
		}
		if dvcExit(tool) && (out["session_action"] != tool || out["action_status"] != "accepted" ||
			out["action_outcome"] != "unknown" || len(out) != 4) {
			return nil, errDVCProtocol
		}
		if tool == "set_approval_mode" {
			data, _ := out["data"].(object)
			if data["scope"] != "toolkit_session" || !validDVCMode(data["mode"]) || !validDVCMode(data["previous_mode"]) {
				return nil, errDVCProtocol
			}
			expected, _ := json.Marshal(object{"tool": tool, "params": object{"mode": data["mode"]}})
			if fmt.Sprintf("%x", sha256.Sum256(expected)) != m.FP {
				return nil, errDVCProtocol
			}
		}
	}
	state, reason, err := dvcOutcome(out, allowed && s.shortResult)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		rejection, _ := out["rejection_reason"].(string)
		out = shortResult(m.Operation, state, reason, rejection)
	}
	if digest.Valid {
		if digest.String != m.Digest {
			return nil, errDVCProtocol
		}
		return out, nil
	}
	// A denial is final without a running event. Never infer approval from a
	// success response for a command that is still awaiting a decision.
	rejected := state == "rejected"
	if err = requireTransition(tx.Exec("UPDATE operations SET state='running' WHERE id=? AND fingerprint=? AND (state IN ('running','unknown') OR (state='queued' AND tool<>'execute_code') OR (? AND state IN ('queued','awaiting_approval')))", m.Operation, m.FP, rejected)); err != nil {
		return nil, err
	}
	if _, err = storeReceipt(tx, m.Operation, out, state, reason, m.Body, true); err != nil {
		return nil, err
	}
	// Both an original response and a negotiated receipt require durable bytes.
	if err = requireTransition(tx.Exec("UPDATE dvc_delivery SET digest=? WHERE operation=? AND digest IS NULL AND EXISTS (SELECT 1 FROM operations WHERE id=? AND result IS NOT NULL)", m.Digest, m.Operation, m.Operation)); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// The legacy size error can follow a successful write. Only a receipt agreed
// both at dispatch and at recovery can refine that unknown outcome.
func dvcOutcome(out object, allowed bool) (string, string, error) {
	_, hasOutcome := out["execution_outcome"]
	_, hasAvailability := out["result_available"]
	if !hasOutcome && !hasAvailability {
		if out["success"] == false && out["error"] == "result_serialization_failed" && out["lifecycle_outcome"] == "unknown" {
			return "unknown", "result_serialization_failed", nil
		}
		if out["success"] == false && out["error"] == "message_too_large" {
			return "unknown", "message_too_large", nil
		}
		return executionOutcome(out), "", nil
	}
	if !allowed || out["success"] != false || out["error"] != "message_too_large" || out["result_available"] != false {
		return "", "", errDVCProtocol
	}
	state, _ := out["execution_outcome"].(string)
	switch state {
	case "succeeded", "unknown", "failed":
		if len(out) == 4 {
			return state, "message_too_large", nil
		}
	case "rejected":
		switch out["rejection_reason"] {
		case "mode_deny", "user_declined", "approval_stale":
			if len(out) == 5 {
				return state, "message_too_large", nil
			}
		}
	}
	return "", "", errDVCProtocol
}
