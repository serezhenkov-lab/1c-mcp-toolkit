package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxBindings      = 128
	maxRegistrations = 32
	registrationTTL  = time.Minute
)

var databaseID = regexp.MustCompile("^[0-9a-f]{64}$")

type channelBinding struct {
	name, database string
	file, dynamic  bool
}
type formConnection struct {
	attempt string
	seen    time.Time
	report  formReport
}
type channelRegistration struct {
	channelBinding
	forms map[string]formConnection
}

func (c *channelRegistration) available(now time.Time) bool {
	if !c.dynamic {
		return true
	}
	for _, f := range c.forms {
		if now.Sub(f.seen) < registrationTTL {
			return true
		}
	}
	return false
}

func (c *channelRegistration) touch(instance, attempt string, now time.Time) bool {
	if c.forms == nil {
		c.forms = make(map[string]formConnection)
	}
	for id, f := range c.forms {
		if now.Sub(f.seen) >= registrationTTL {
			delete(c.forms, id)
		}
	}
	if _, exists := c.forms[instance]; !exists && len(c.forms) >= maxRegistrations {
		return false
	}
	f := c.forms[instance]
	if f.attempt != attempt {
		f = formConnection{attempt: attempt}
	}
	f.seen = now
	c.forms[instance] = f
	return true
}

// Registration serializes name reservations, not disk reconciliation or status reads.
// Persist the binding independently of the volatile form lease. In particular a
// restart with a pending file must never let a different database claim its name.
type channelRegistry struct {
	dvc      *dvcHub
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	cfg      settings
	j        *journal
	monitor  *proxyMonitor
	router   *sync.Mutex
	lanes    map[string]*lane
	servers  map[string]*mcp.Server
	mu       sync.Mutex
	bindings map[string]channelBinding
	locks    []*os.File
	folder   string
}

func openRegistry(parent context.Context, cfg settings, j *journal, monitor *proxyMonitor, mu *sync.Mutex, lanes map[string]*lane, servers map[string]*mcp.Server) (*channelRegistry, error) {
	ctx, cancel := context.WithCancel(parent)
	r := &channelRegistry{ctx: ctx, cancel: cancel, cfg: cfg, j: j, monitor: monitor, router: mu, lanes: lanes, servers: servers, bindings: map[string]channelBinding{}, folder: filepath.Join(cfg.exchange, ".registration")}
	if err := r.load(); err != nil {
		r.close()
		return nil, err
	}
	if err := r.startFiles(); err != nil {
		if len(cfg.Channels) > 0 || len(r.locks) > 0 {
			r.close()
			return nil, err
		}
		log.Print("File registration unavailable. HTTP registration remains enabled.")
	}
	return r, nil
}
func (r *channelRegistry) close() {
	r.cancel()
	r.mu.Lock()
	r.mu.Unlock() // wait for any reservation that is starting workers
	r.wg.Wait()
	for _, lock := range r.locks {
		lock.Close()
	}
}
func (r *channelRegistry) load() error {
	for _, name := range r.cfg.Channels {
		r.bindings[strings.ToLower(name)] = channelBinding{name: name, file: true}
	}
	if name := r.cfg.httpChannel; name != "" {
		r.bindings[strings.ToLower(name)] = channelBinding{name: name}
	}
	if _, err := r.j.db.Exec("CREATE TABLE IF NOT EXISTS channel_binding(name TEXT PRIMARY KEY COLLATE NOCASE, database_id TEXT NOT NULL, file INTEGER NOT NULL, dynamic INTEGER NOT NULL)"); err != nil {
		return err
	}
	rows, err := r.j.db.Query("SELECT name,database_id,file,dynamic FROM channel_binding")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var b channelBinding
		if err := rows.Scan(&b.name, &b.database, &b.file, &b.dynamic); err != nil {
			return err
		}
		key := strings.ToLower(b.name)
		prev, configured := r.bindings[key]
		if r.cfg.dormantDVC[key] || !validChannel.MatchString(b.name) || !databaseID.MatchString(b.database) || (configured && (prev.name != b.name || prev.file != b.file || b.dynamic && b.file)) {
			return errors.New("channel binding conflicts with configuration")
		}
		if configured {
			b.dynamic = false
		}
		r.bindings[key] = b
		if l := r.lanes[b.name]; l != nil {
			l.mutex.Lock()
			l.registration.channelBinding = b
			l.mutex.Unlock()
		}
	}
	return rows.Err()
}

func (r *channelRegistry) claimLegacy(l *lane, claim func() bool) bool {
	if r == nil {
		return claim()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b, exists := r.bindings[strings.ToLower(l.name)]
	return (!exists || b.name == l.name && !b.file && b.database == "") && claim()
}

func (r *channelRegistry) bind(name, db, instance, attempt string, file bool, now time.Time) (channelBinding, string) {
	if !validChannel.MatchString(name) || !filepath.IsLocal(name) || !databaseID.MatchString(db) || !canonical(instance) || !canonical(attempt) {
		return channelBinding{}, "invalid_registration"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attach(name, db, instance, attempt, file, now)
}

// Called before the file scanner starts. A previous client may still be
// waiting for its receipt, so reconciliation cannot depend on a new join.
func (r *channelRegistry) resumeDeliveries() error {
	for _, b := range r.bindings {
		if !b.dynamic || !b.file {
			continue
		}
		var pending bool
		if err := r.j.db.QueryRow("SELECT EXISTS(SELECT 1 FROM file_dispatch WHERE channel=? AND (cleaned=0 OR (receipt GLOB 'v1:*' AND ack_reaped=0)))", b.name).Scan(&pending); err != nil {
			return err
		}
		if pending {
			if _, reason := r.attach(b.name, b.database, "", "", true, time.Now()); reason != "" {
				return errors.New(reason)
			}
		}
	}
	return nil
}

func (r *channelRegistry) attach(name, db, instance, attempt string, file bool, now time.Time) (channelBinding, string) {
	if r.cfg.dormantDVC[strings.ToLower(name)] || r.dvc != nil && r.dvc.routes[strings.ToLower(name)] != nil {
		return channelBinding{}, "channel_conflict"
	}
	if r.ctx.Err() != nil {
		return channelBinding{}, "registration_unavailable"
	}
	key := strings.ToLower(name)
	b, known := r.bindings[key]
	if !known {
		dynamic := 0
		for _, entry := range r.bindings {
			if entry.dynamic {
				dynamic++
			}
		}
		if dynamic >= maxBindings {
			return b, "registration_limit"
		}
		b = channelBinding{name: name, file: file, dynamic: true}
	} else if b.name != name || b.file != file || (b.database != "" && b.database != db) {
		return b, "channel_conflict"
	}
	r.router.Lock()
	if !known {
		for other, route := range r.lanes {
			if other == name || !strings.EqualFold(other, name) {
				continue
			}
			route.mutex.Lock()
			busy := route.busyLocked(now)
			route.mutex.Unlock()
			if busy {
				r.router.Unlock()
				return b, "channel_conflict"
			}
		}
	}
	l := r.lanes[name]
	if l == nil && b.dynamic {
		l = newLane(name)
		l.ctx = r.ctx
		l.monitor = r.monitor
		r.lanes[name] = l
	}
	r.router.Unlock()
	if l != nil {
		l.mutex.Lock()
		same := l.registration.database == db && l.fileChannel == file
		if same {
			ok := l.registration.touch(instance, attempt, now)
			if ok && !file {
				l.lastSeen = now
				l.available.Store(true)
			}
			l.mutex.Unlock()
			if !ok {
				return b, "registration_limit"
			}
			return b, ""
		}
		// An MCP lookup may have allocated an unused HTTP lane. Fence it before
		// replacing it so even cached SDK handlers cannot dispatch on the old route.
		if l.retired || l.registration.database != "" || !l.fileChannel && l.busyLocked(now) {
			l.mutex.Unlock()
			return b, "channel_conflict"
		}
		if !l.fileChannel {
			l.retired = true
		}
		l.mutex.Unlock()
	}
	committed := false
	defer func() {
		if !committed && l != nil && !l.fileChannel {
			l.mutex.Lock()
			l.retired = false
			l.mutex.Unlock()
		}
	}()
	var lock *os.File
	root := r.cfg.exchange
	if file && b.dynamic {
		root = filepath.Join(r.folder, "files")
		dir := filepath.Join(root, name)
		if plain(root, true) != nil || ensureDirectory(dir) != nil {
			return b, "registration_unavailable"
		}
		var err error
		lock, err = lockDir(dir)
		if err != nil {
			return b, "channel_busy"
		}
		defer func() {
			if !committed {
				lock.Close()
			}
		}()
	} else if file && (l == nil || !l.fileChannel) {
		return b, "channel_not_configured"
	}
	if b.database == "" {
		// A pre-upgrade journal may already contain outstanding deliveries for a
		// removed file channel. Do not silently convert it into a dynamic channel.
		if b.dynamic {
			var prior bool
			if err := r.j.db.QueryRow("SELECT EXISTS(SELECT 1 FROM file_channel WHERE channel=? COLLATE NOCASE)", name).Scan(&prior); err != nil || prior {
				return b, "channel_conflict"
			}
		}
		if _, err := r.j.db.Exec("INSERT INTO channel_binding(name,database_id,file,dynamic) VALUES(?,?,?,?)", name, db, file, b.dynamic); err != nil {
			return b, "registration_unavailable"
		}
		b.database = db
	}
	r.bindings[key] = b
	next := l
	if next == nil || file && !next.fileChannel {
		next = newLane(name)
		next.ctx = r.ctx
		next.monitor = r.monitor
		next.fileChannel = file
		if file {
			next.blocked = true
			next.diag.reason = "initializing"
		}
	}
	next.mutex.Lock()
	next.registration.channelBinding = b
	if instance != "" {
		next.registration.touch(instance, attempt, now)
	}
	next.retired = false
	if !file {
		next.lastSeen = now
		next.available.Store(true)
	}
	next.mutex.Unlock()
	if next != l {
		r.router.Lock()
		r.lanes[name] = next
		delete(r.servers, name)
		r.router.Unlock()
	}
	if lock != nil {
		r.locks = append(r.locks, lock)
		r.wg.Add(2)
		go func() { defer r.wg.Done(); next.serveFiles(r.ctx, root, r.j) }()
		go func() { defer r.wg.Done(); next.observeForms(r.ctx) }()
	}
	committed = true
	if r.monitor != nil && r.cfg.Monitor.Channels == nil {
		r.monitor.includeChannel(name, file)
	}
	return b, ""
}

func (l *lane) busyLocked(now time.Time) bool {
	return l.host != nil || l.active != nil || l.control != nil || len(l.diag.waiters) > 0 || len(l.slot) > 0 || !l.lastSeen.IsZero() && now.Sub(l.lastSeen) < registrationTTL
}

func (r *channelRegistry) poll(w http.ResponseWriter, req *http.Request, l *lane) bool {
	h := req.Header
	if h.Get("X-Toolkit-Database") == "" {
		w.Header().Set("X-Toolkit-Registration", "1")
		w.WriteHeader(http.StatusNoContent)
		return false
	}
	_, reason := r.bind(l.name, h.Get("X-Toolkit-Database"), h.Get("X-Toolkit-Instance"), h.Get("X-Toolkit-Attempt"), false, time.Now())
	if reason != "" {
		writeJSON(w, 409, failure(reason))
		return false
	}
	return true
}
func (r *channelRegistry) disconnect(w http.ResponseWriter, req *http.Request) {
	name := req.URL.Query().Get("channel")
	if name == "" {
		name = "default"
	}
	r.router.Lock()
	l := r.lanes[name]
	r.router.Unlock()
	if l != nil && !l.fileChannel {
		id := req.Header.Get("X-Toolkit-Instance")
		l.mutex.Lock()
		if f, ok := l.registration.forms[id]; ok && f.attempt == req.Header.Get("X-Toolkit-Attempt") {
			delete(l.registration.forms, id)
			if l.httpReport.instance == id {
				l.httpReport = formReport{}
				l.connection = nil
				l.observed = time.Time{}
			}
			if len(l.registration.forms) == 0 {
				l.available.Store(false)
				l.observed = time.Time{}
				l.connection = nil
			}
		}
		l.mutex.Unlock()
	}
	w.WriteHeader(204)
}
