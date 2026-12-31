package main

import (
	"context"
	"maps"
	"strings"
	"time"
)

// Incompatible legacy records are retained in their original journals.
// The monitor gets only a display record, never a live executor or its history.
func (reg *channelRegistry) deactivate(name string) {
	key := strings.ToLower(name)
	reg.obsolete.Store(key, true)
	for id, l := range reg.lanes {
		if strings.EqualFold(id, name) {
			l.mutex.Lock()
			l.retired = true
			l.mutex.Unlock()
			name = id
		}
	}
	m := reg.monitor
	if m == nil || m.history == nil {
		return
	}
	scope := maps.Clone(m.visible())
	c, known := scope[name]
	if !known && m.explicitScope {
		return
	}
	if scope == nil {
		scope = make(map[string]channelInfo)
	}
	c.dvc = nil
	c.linkedKey = ""
	c.obsolete = true
	c.historyKey = "obsolete:" + key
	c.Connection = "obsolete"
	scope[name] = c
	m.history.extra.Store(&scope)
}

func (reg *channelRegistry) disabled(name string) bool {
	if reg == nil {
		return false
	}
	_, ok := reg.obsolete.Load(strings.ToLower(name))
	return ok
}

// Identity is independent of the active adapter. Local registrations never
// supply or update the protected endpoint's principal or its agent credential.
const channelIdentitySchema = `CREATE TABLE IF NOT EXISTS channel_endpoint (
 name TEXT PRIMARY KEY COLLATE NOCASE, database_id TEXT NOT NULL,
 profile TEXT NOT NULL, binding TEXT NOT NULL UNIQUE, principal TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS channel_store (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), version INTEGER NOT NULL, id TEXT NOT NULL
)`

type storedEndpoint struct {
	name, db, profile, binding, principal string
}

// Reserve names before starting file discovery. The second journal may have
// been restored from an older backup or be missing entirely.
func (reg *channelRegistry) loadEndpoints() error {
	rows, err := reg.j.db.Query("SELECT name,database_id,profile,binding,principal FROM channel_endpoint")
	if err != nil {
		return err
	}
	defer rows.Close()
	reg.endpoints = make(map[string]storedEndpoint)
	for rows.Next() {
		var e storedEndpoint
		if err := rows.Scan(&e.name, &e.db, &e.profile, &e.binding, &e.principal); err != nil {
			return err
		}
		reg.endpoints[strings.ToLower(e.name)] = e
	}
	return rows.Err()
}

func (r *dvcRoute) matchesEndpoint() bool {
	return r.matchesEndpointContext(context.Background())
}

func (r *dvcRoute) matchesEndpointContext(ctx context.Context) bool {
	reg := r.h.registry
	if reg == nil {
		return false
	}
	var ok int
	return reg.j.db.QueryRowContext(ctx, `SELECT 1 FROM channel_endpoint WHERE name=? COLLATE BINARY
 AND database_id=? AND profile=? AND binding=? AND principal=?`, r.name, r.db, r.h.proxy, r.binding, r.principal).Scan(&ok) == nil
}

// Called only after the DVC peer confirms the profile and generation. A retry
// can complete a missing record, but cannot overwrite an existing identity.
func (r *dvcRoute) confirmEndpoint() bool {
	reg := r.h.registry
	if reg == nil {
		return true
	}
	_, err := reg.j.db.Exec("INSERT OR IGNORE INTO channel_endpoint(name,database_id,profile,binding,principal) VALUES(?,?,?,?,?)", r.name, r.db, r.h.proxy, r.binding, r.principal)
	return err == nil && r.matchesEndpoint()
}

func (r *channelRegistry) hasUnresolvedDelivery(name string) bool {
	var pending bool
	err := r.j.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM file_dispatch WHERE channel=? AND cleaned=0)
 OR EXISTS(SELECT 1 FROM operations WHERE channel=? AND state IN ('queued','running','awaiting_approval','unknown'))`, name, name).Scan(&pending)
	return err != nil || pending
}

// Caller holds registry.mu and router. A configured worker may exist without
// owning the channel. Never substitute a different spelling or a different DB.
func (h *dvcHub) endpointRefusal(m dvcHello) string {
	reg := h.registry
	if reg.disabled(m.Channel) {
		return "channel_obsolete"
	}
	if reg == nil {
		if h.conflict(m.Channel) {
			return "channel_conflict"
		}
		return ""
	}
	key := strings.ToLower(m.Channel)
	b, known := reg.bindings[key]
	if known && b.name != m.Channel {
		return "channel_conflict"
	}
	if known && b.database != "" && b.database != m.DB {
		return "database_mismatch"
	}
	var conflict bool
	if err := reg.j.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM channel_endpoint WHERE name=? AND
 (name<>? COLLATE BINARY OR database_id<>? OR profile<>? OR binding<>? OR principal<>?))`, m.Channel, m.Channel, m.DB, h.proxy, m.Binding, m.Principal).Scan(&conflict); err != nil {
		return "storage_unavailable"
	}
	if conflict {
		return "peer_mismatch"
	}
	for name, l := range h.lanes {
		if !strings.EqualFold(name, m.Channel) {
			continue
		}
		if name != m.Channel {
			return "channel_conflict"
		}
		l.mutex.Lock()
		l.expireFormsLocked(time.Now(), "", "")
		busy := l.retired || l.resetting || l.host != nil || l.active != nil || l.control != nil || len(l.slot) > 0 || len(l.diag.waiters) > 0 || len(l.registration.forms) > 0 || l.restricted != "" || l.registration.database == "" && l.busyLocked(time.Now())
		l.mutex.Unlock()
		if busy {
			return "channel_busy"
		}
	}
	if reg.hasUnresolvedDelivery(m.Channel) {
		return "reconciliation_required"
	}
	return ""
}

func (l *lane) expireFormsLocked(now time.Time, instance, attempt string) {
	had := len(l.registration.forms) > 0
	for id, f := range l.registration.forms {
		if id == instance && f.attempt == attempt {
			continue
		}
		if now.Sub(f.seen) >= registrationTTL {
			f.release()
			delete(l.registration.forms, id)
		}
	}
	if had && len(l.registration.forms) == 0 {
		l.endRegistrationLocked()
	}
}

// A local adapter is selectable only after registration commit. An inactive
// protected endpoint is not a fallback executor.
func (o *channelOwners) localActive(name string) bool {
	return o.routeFor(name).local
}

// A DVC-only reconnect must keep its status session usable, but an
// intervening HTTP/file registration invalidates that original stream.
type adapterStamp struct {
	owner     *channelOwner
	lastLocal uint64
	local     bool
}

func (o *channelOwners) routeFor(name string) adapterStamp {
	o.mu.Lock()
	c := o.channels[strings.ToLower(name)]
	o.mu.Unlock()
	if c == nil {
		return adapterStamp{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.binding.name != name {
		return adapterStamp{}
	}
	return adapterStamp{owner: c, lastLocal: c.lastLocal, local: len(c.forms) > 0 && (c.transport == routeHTTP || c.transport == routeFile)}
}

func (r *dvcRoute) canYield(name, db string) bool {
	if r.name != name || r.db != db {
		return false
	}
	r.mu.Lock()
	idle := r.active == nil && !r.resetting && !r.occupied.Load() && r.reason != "reconciliation_required"
	r.mu.Unlock()
	if !idle || !r.matchesEndpoint() {
		return false
	}
	var pending bool
	err := r.h.j.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM dvc_delivery WHERE binding=? AND digest IS NULL)
 OR EXISTS(SELECT 1 FROM operations WHERE channel=? AND (state IN ('queued','running','awaiting_approval') OR (`+dvcUnknown+`)))`, r.binding, name).Scan(&pending)
	return err == nil && !pending
}
