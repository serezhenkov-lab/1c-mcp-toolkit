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

	"github.com/google/uuid"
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
	debugNumber int
	journal     *debugQueue
	receipt     string
	lease       *formLease
	monitor     formDetails
	attempt     string
	seen        time.Time
	report      formReport
}
type channelRegistration struct {
	route routeStamp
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
		if now.Sub(f.seen) >= registrationTTL && (id != instance || f.attempt != attempt) {
			delete(c.forms, id)
		}
	}
	if _, exists := c.forms[instance]; !exists && len(c.forms) >= maxRegistrations {
		return false
	}
	f := c.forms[instance]
	if f.attempt != attempt {
		f = formConnection{attempt: attempt, monitor: formDetails{started: now}}
	}
	f.seen = now
	c.forms[instance] = f
	return true
}

// Registration serializes name reservations, not disk reconciliation or status reads.
// Persist the binding independently of the volatile form lease. In particular a
// restart with a pending file must never let a different database claim its name.
type channelRegistry struct {
	homes           databaseHomes
	storeID         string
	obsolete        sync.Map
	endpoints       map[string]storedEndpoint
	owners          channelOwners
	dvc             *dvcHub
	ctx             context.Context
	cancel          context.CancelFunc
	wg              sync.WaitGroup
	cfg             settings
	j               *journal
	monitor         *proxyMonitor
	router          *sync.Mutex
	lanes           map[string]*lane
	servers         map[string]*mcp.Server
	mu              sync.Mutex
	bindings        map[string]channelBinding
	locks           []*os.File
	fileLocks       map[string]*os.File
	configuredFiles map[string]*lane
	folder          string
}

func openRegistry(parent context.Context, cfg settings, j *journal, monitor *proxyMonitor, mu *sync.Mutex, lanes map[string]*lane, servers map[string]*mcp.Server) (*channelRegistry, error) {
	ctx, cancel := context.WithCancel(parent)
	r := &channelRegistry{ctx: ctx, cancel: cancel, cfg: cfg, j: j, monitor: monitor, router: mu, lanes: lanes, servers: servers, bindings: map[string]channelBinding{}, folder: filepath.Join(cfg.exchange, ".registration")}
	if err := r.load(); err != nil {
		r.close()
		return nil, err
	}
	if cfg.DatabaseMove != nil {
		if err := r.moveDatabase(*cfg.DatabaseMove, time.Now()); err != nil {
			r.close()
			return nil, err
		}
	}
	if err := r.loadHomes(); err != nil {
		r.close()
		return nil, err
	}
	if cfg.RequireIdentity {
		for _, b := range r.bindings {
			if _, ok := r.homes.current.Load(b.database); !ok && b.database != "" {
				r.deactivate(b.name)
			}
		}
		for _, e := range r.endpoints {
			if _, ok := r.homes.current.Load(e.db); !ok {
				r.deactivate(e.name)
			}
		}
	}
	if err := r.recoverHTTP(); err != nil {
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
	if _, err := r.j.db.Exec(databaseSchema); err != nil {
		return err
	}
	if _, err := r.j.db.Exec(channelIdentitySchema + localRebindSchema); err != nil {
		return err
	}
	if _, err := r.j.db.Exec("INSERT OR IGNORE INTO channel_store VALUES(1,1,?)", uuid.NewString()); err != nil {
		return err
	}
	if err := r.j.db.QueryRow("SELECT id FROM channel_store WHERE singleton=1 AND version=1").Scan(&r.storeID); err != nil || !canonical(r.storeID) {
		return errors.New("unsupported channel store")
	}
	if err := r.loadEndpoints(); err != nil {
		return err
	}
	for _, name := range r.cfg.Channels {
		r.bindings[strings.ToLower(name)] = channelBinding{name: name, file: true}
		if r.configuredFiles == nil {
			r.configuredFiles = map[string]*lane{}
		}
		r.configuredFiles[name] = r.lanes[name]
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
			if !validChannel.MatchString(b.name) {
				return errors.New("invalid stored channel name")
			}
			r.deactivate(b.name)
			continue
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
	if r.cfg.RequireIdentity {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b, exists := r.bindings[strings.ToLower(l.name)]
	return !r.disabled(l.name) && (!exists || b.name == l.name && !b.file && b.database == "") && claim()
}

func (r *channelRegistry) bind(name, db, instance, attempt string, file bool, now time.Time) (channelBinding, string) {
	id, valid := parseIdentity(db)
	if !validChannel.MatchString(name) || !filepath.IsLocal(name) || !valid || !canonical(instance) || !canonical(attempt) {
		return channelBinding{}, "invalid_registration"
	}
	db = id.id
	// Wait for a running directory scan without holding the registry lock.
	// Recheck the pointer under the registry lock before using the fence.
	var fenced *lane
	if !file {
		r.router.Lock()
		current := r.lanes[name]
		r.router.Unlock()
		if current != nil && current.fileChannel {
			current.owner.Lock()
			defer current.owner.Unlock()
			fenced = current
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := strings.ToLower(name)
	if r.disabled(name) {
		return channelBinding{}, "channel_obsolete"
	}
	if r.dvc != nil {
		r.router.Lock()
		_, held := r.dvc.reserved(key, now)
		r.router.Unlock()
		if held {
			return channelBinding{}, "channel_busy"
		}
	}
	if _, reserved := r.endpoints[key]; reserved && r.dvc == nil {
		return channelBinding{}, "channel_conflict"
	}
	b, known := r.bindings[key]
	if known && (b.name != name || b.database == "" && b.file != file || b.database != "" && b.database != db) {
		return b, "channel_conflict"
	}
	if !known && len(r.bindings) >= maxBindings+len(r.cfg.Channels) {
		return b, "registration_limit"
	}
	endpoint := r.endpoints[key]
	if endpoint.db != "" && endpoint.db != db {
		return b, "channel_conflict"
	}
	if why := r.admitDatabase(id, b.database != "" || endpoint.db != ""); why != "" {
		return b, why
	}
	r.router.Lock()
	l := r.lanes[name]
	r.router.Unlock()
	if !file && l != nil && l.fileChannel && l != fenced {
		return b, "channel_busy"
	}
	var restart *job
	if l != nil {
		l.mutex.Lock()
		if l.fileChannel == file {
			if file && l.registration.database == db {
				restart = l.expiringRestartLocked(instance, now)
			}
			l.expireFormsLocked(now, instance, attempt)
		} else {
			l.expireFormsLocked(now, "", "")
		}
		l.mutex.Unlock()
	}
	via := routeHTTP
	if file {
		via = routeFile
	}
	lease, reason := r.owners.reserve(channelBinding{name: name, database: db, dynamic: !known || b.dynamic, file: file}, via, instance, attempt)
	if reason != "" {
		if reason == "channel_busy" {
			reason = "channel_conflict"
		}
		return b, reason
	}
	b, reason = r.attach(name, db, instance, attempt, file, now, restart)
	if reason != "" {
		lease.rollback()
		return b, reason
	}
	r.router.Lock()
	l = r.lanes[name]
	defer r.router.Unlock()
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if !lease.commit() {
		return b, "channel_conflict"
	}
	if r.dvc != nil {
		// A live local owner supersedes a refused DVC attempt, even if it
		// disconnects again before the operator opens the monitor.
		delete(r.dvc.refusals, key)
	}
	l.parked = false
	changedRoute := l.registration.route != lease.stamp()
	if changedRoute {
		l.registration.route = lease.stamp()
		delete(r.servers, name)
	}
	f := l.registration.forms[instance]
	if f.lease != lease {
		f.receipt = uuid.NewString()
		f.journal = nil
		f.debugNumber = 0
	}
	f.lease = lease
	l.registration.forms[instance] = f
	if l.httpDebug != nil && !l.httpDebug.validLocked() {
		l.dropHTTPDebugLocked()
		delete(r.servers, name)
		l.publishLocked(false)
	}
	if changedRoute {
		l.publishLocked(false)
	}
	return b, ""
}

func (f formConnection) release() {
	if f.lease != nil {
		f.lease.leave()
		f.lease.owner.reconciled(f.lease.generation)
	}
}

// pollForm marks delivery while holding the same mutex. A file publication,
// in contrast, can already be in progress outside this lock.
func (l *lane) endRegistrationLocked() {
	l.dropHTTPDebugLocked()
	if l.monitor != nil {
		if c, ok := l.monitor.observationSource(l.name); ok && c.linkedDVC != nil && c.dvc == c.linkedDVC {
			l.monitor.publishCatalog(l.name, c.dvc, catalogObservation{toolPublication: c.dvc.publication})
		}
	}
	l.epoch++
	l.endFileDebugLocked()
	close(l.changed)
	l.changed = make(chan struct{})
	l.available.Store(false)
	l.observed = time.Time{}
	l.connection = nil
	if l.fileChannel {
		return
	}
	for _, j := range []*job{l.control, l.active} {
		if j == nil || j.dispatched {
			continue
		}
		out := failure("consumer_changed")
		out["started"] = false
		out["command_id"] = j.id
		j.done <- out
		l.removeLocked(j)
	}
}

// Called before the file scanner starts. A previous client may still be
// waiting for its receipt, so reconciliation cannot depend on a new join.
func (r *channelRegistry) resumeDeliveries() error {
	for _, b := range r.bindings {
		if r.disabled(b.name) {
			continue
		}
		if !(b.dynamic && b.file || !b.dynamic && b.name == r.cfg.httpChannel && b.database != "") {
			continue
		}
		var pending bool
		if err := r.j.db.QueryRow("SELECT EXISTS(SELECT 1 FROM file_dispatch WHERE channel=? AND (cleaned=0 OR (receipt GLOB 'v1:*' AND ack_reaped=0)))", b.name).Scan(&pending); err != nil {
			return err
		}
		if pending {
			if _, reason := r.attach(b.name, b.database, "", "", true, time.Now(), nil); reason != "" {
				return errors.New(reason)
			}
		}
	}
	return nil
}

// While the old form waits up to 120s for its successor it stops renewing
// its minute-long registration. Only a claimed restart can bridge that gap.
// Capture the original receipt before expiry releases the old lease.
func (l *lane) expiringRestartLocked(instance string, now time.Time) *job {
	j := l.active
	if j == nil || j.tool != "restart_1c_session" || !j.dispatched || j.stage != "claimed" ||
		j.epoch != l.epoch || !now.Before(j.deadline) || l.control != nil || len(l.registration.forms) != 1 {
		return nil
	}
	for old, f := range l.registration.forms {
		if old != instance && now.Sub(f.seen) >= registrationTTL && f.receipt != "" && j.forms[old] == f.receipt {
			return j
		}
	}
	return nil
}

func (r *channelRegistry) attach(name, db, instance, attempt string, file bool, now time.Time, restart *job) (channelBinding, string) {
	if r.cfg.dormantDVC[strings.ToLower(name)] {
		return channelBinding{}, "channel_conflict"
	}
	if r.dvc != nil {
		if remote := r.dvc.routes[strings.ToLower(name)]; remote != nil && !r.owners.localActive(name) && !remote.canYield(name, db) {
			return channelBinding{}, "channel_conflict"
		}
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
	} else if b.name != name || b.database == "" && b.file != file || (b.database != "" && b.database != db) {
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
	switching := known && b.file != file
	if l != nil {
		l.mutex.Lock()
		if l.retired {
			l.mutex.Unlock()
			return b, "channel_conflict"
		}
		same := l.registration.database == db && l.fileChannel == file
		if same {
			if file && len(l.registration.forms) == 0 && (l.active != nil || l.control != nil) &&
				(restart == nil || l.active != restart || l.control != nil || restart.stage != "claimed" ||
					l.resetting || l.blocked || l.restricted != "") {
				l.mutex.Unlock()
				return b, "reconciliation_required"
			}
			ok := l.registration.touch(instance, attempt, now)
			if ok && !file {
				l.lastSeen = now
				l.available.Store(true)
			}
			l.mutex.Unlock()
			if !ok {
				return b, "registration_limit"
			}
			if r.monitor != nil {
				r.monitor.includeChannel(name, file)
			}
			return b, ""
		}
		// An MCP lookup may have allocated an unused HTTP lane. Fence it before
		// replacing it so even cached SDK handlers cannot dispatch on the old route.
		if switching {
			if l.resetting || l.host != nil || l.active != nil || l.control != nil || len(l.slot) > 0 || len(l.diag.waiters) > 0 || len(l.registration.forms) > 0 || l.restricted != "" {
				l.mutex.Unlock()
				return b, "channel_conflict"
			}
			l.retired = true
		} else if l.retired || l.registration.database != "" || !l.fileChannel && l.busyLocked(now) {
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
		if !committed && l != nil && (!l.fileChannel || switching) {
			l.mutex.Lock()
			l.retired = false
			l.mutex.Unlock()
		}
	}()
	var lock *os.File
	root := r.cfg.exchange
	startFiles := file && (b.dynamic || name == r.cfg.httpChannel)
	if startFiles {
		if b.dynamic {
			root = filepath.Join(r.folder, "files")
		}
		dir := filepath.Join(root, name)
		if plain(root, true) != nil || ensureDirectory(dir) != nil {
			return b, "registration_unavailable"
		}
		if r.fileLocks[name] == nil {
			var err error
			lock, err = lockDir(dir)
			if err != nil {
				return b, "channel_busy"
			}
		}
		defer func() {
			if !committed && lock != nil {
				lock.Close()
			}
		}()
	} else if file && (l == nil || !l.fileChannel) && r.configuredFiles[name] == nil {
		return b, "channel_not_configured"
	}
	if switching {
		// A cleaned delivery has a durable result. A final ack left by a
		// closing form stays on disk and under retention protection until
		// the next file session. It cannot cause another dispatch.
		if instance != "" && r.hasUnresolvedDelivery(name) {
			return b, "reconciliation_required"
		}
		// Configured channels keep the configured startup route. Their file
		// worker, lock and debugger remain attached to the original lane.
		if b.dynamic {
			if err := requireTransition(r.j.db.Exec("UPDATE channel_binding SET file=? WHERE name=? AND database_id=? AND dynamic=1 AND file=?", file, name, db, b.file)); err != nil {
				return b, "registration_unavailable"
			}
		}
		b.file = file
		if l != nil && l.stopFiles != nil && r.configuredFiles[name] != l {
			l.stopFiles()
		}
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
	if file && r.configuredFiles[name] != nil {
		next = r.configuredFiles[name]
	} else if next == nil || switching || file && !next.fileChannel {
		next = newLane(name)
		next.configuredHTTP = !file && !b.dynamic
		next.ctx = r.ctx
		next.monitor = r.monitor
		next.fileChannel = file
		if file {
			next.debugger = r.cfg.newFileDebugger(next, r.cfg.DebugFileChannels)
			next.blocked = true
			next.diag.reason = "initializing"
		}
	}
	next.mutex.Lock()
	if next.registration.database != b.database {
		next.lastConnection = lastConnection{}
	}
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
		if r.fileLocks == nil {
			r.fileLocks = map[string]*os.File{}
		}
		r.fileLocks[name] = lock
	}
	if startFiles {
		fileCtx, stop := context.WithCancel(r.ctx)
		next.stopFiles = stop
		r.wg.Add(2)
		go func() {
			defer r.wg.Done()
			if next.debugger != nil {
				defer next.debugger.close()
			}
			next.serveFiles(fileCtx, root, r.j)
		}()
		go func() { defer r.wg.Done(); next.observeForms(fileCtx) }()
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
	b, reason := r.bind(l.name, h.Get("X-Toolkit-Database"), h.Get("X-Toolkit-Instance"), h.Get("X-Toolkit-Attempt"), false, time.Now())
	if reason != "" {
		writeJSON(w, 409, failure(b.registrationReason(l.name, h.Get("X-Toolkit-Database"), reason)))
		return false
	}
	receipt := r.receipt(l.name, h.Get("X-Toolkit-Instance"), h.Get("X-Toolkit-Attempt"))
	if receipt == "" {
		writeJSON(w, 409, failure("stale_attempt"))
		return false
	}
	w.Header().Set("X-Toolkit-Lease", receipt)
	r.pollDebugJournal(w, b, h.Get("X-Toolkit-Instance"), receipt, h.Get(debugJournalHeader))
	r.localDebugForm(b.name, h.Get("X-Toolkit-Instance"), receipt, h.Get(localJournalHeader))
	if r.negotiateHTTPDebug(b, h.Get("X-Toolkit-Instance"), receipt, h) {
		w.Header().Set(httpDebugHeader, "1")
	}
	return true
}

func (r *channelRegistry) receipt(name, id, attempt string) string {
	r.router.Lock()
	l := r.lanes[name]
	r.router.Unlock()
	if l == nil {
		return ""
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if f, ok := l.registration.forms[id]; ok && f.attempt == attempt {
		return f.receipt
	}
	return ""
}

func (r *channelRegistry) leave(name, id, attempt, receipt string, file bool) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.router.Lock()
	l := r.lanes[name]
	r.router.Unlock()
	if l != nil && l.fileChannel == file {
		l.mutex.Lock()
		defer l.mutex.Unlock()
		if f, ok := l.registration.forms[id]; ok && f.attempt == attempt {
			if (file || receipt != "") && (receipt == "" || f.receipt != receipt) {
				return "stale_attempt"
			}
			f.release()
			delete(l.registration.forms, id)
			if l.httpReport.instance == id {
				l.httpReport = formReport{}
				l.httpDetails = formDetails{}
				l.connection = nil
				l.observed = time.Time{}
			}
			if len(l.registration.forms) == 0 {
				l.endRegistrationLocked()
				if l.active != nil || l.control != nil || len(l.diag.waiters) > 0 {
					return "reconciling"
				}
				return "released"
			}
			return "other_forms"
		}
		if len(l.registration.forms) > 0 {
			return "stale_attempt"
		}
		if l.active != nil || l.control != nil || len(l.diag.waiters) > 0 {
			return "reconciling"
		}
	}
	return "already_absent"
}

func (r *channelRegistry) disconnect(w http.ResponseWriter, req *http.Request) {
	name := req.URL.Query().Get("channel")
	if name == "" {
		name = "default"
	}
	state := r.leave(name, req.Header.Get("X-Toolkit-Instance"), req.Header.Get("X-Toolkit-Attempt"), req.Header.Get("X-Toolkit-Lease"), false)
	w.Header().Set("X-Toolkit-Release", state)
	w.WriteHeader(204)
}

func (b channelBinding) registrationReason(name, db, reason string) string {
	if id, ok := parseIdentity(db); ok {
		db = id.id
	}
	if reason == "channel_conflict" && b.name == name && b.database != "" && b.database == db {
		return "channel_busy"
	}
	return reason
}
