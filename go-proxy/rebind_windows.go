package main

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"net/http"
	"strings"
	"time"
)

const rebindCap = "rebind_v1"

func (c channelInfo) priorRoute() *dvcRoute {
	if c.dvc != nil {
		return c.dvc
	}
	return c.linkedDVC
}

// Called only by the second Hello under registry.mu and router. A different
// peer must neither claim the name nor consume the selected form's proof.
func (h *dvcHub) applyRebind(m dvcHello, id databaseIdentity, s *dvcSession, v rebindVersion) string {
	f, key := v.denial, strings.ToLower(m.Channel)
	if m.Resume == nil || *m.Resume || f.originalAttempt == m.Attempt || f.plugin != s.plugin || f.instance != m.Instance || f.binding != m.Binding ||
		f.principal != m.Principal || f.id != id || m.Proof == "" || subtle.ConstantTimeCompare([]byte(m.Proof), []byte(f.challenge)) != 1 ||
		h.monitor == nil || !h.monitor.canManage() || !h.rebindVisible(m.Channel) {
		return "access_denied"
	}
	if l := v.lane; l != nil {
		if !l.owner.TryLock() {
			return "channel_busy"
		}
		defer l.owner.Unlock()
	}
	current, why := h.rebindState(m.Channel, time.Now())
	if why != "" || current != v {
		return "access_denied"
	}
	delete(h.reservations, key)
	delete(h.refusals, key)
	// The durable revision in dvc_rebind is authoritative. A failed UI
	// audit update must never retry the replacement.
	outcome := "failed"
	defer func() {
		_, _ = h.monitor.history.db.Exec(`UPDATE channel_actions SET outcome=?
			WHERE id=(SELECT max(id) FROM channel_actions WHERE channel=? AND action='rebind') AND outcome='waiting_form'`, outcome, m.Channel)
	}()
	if r := v.route; r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.revision != v.routeRevision || r.active != nil || r.occupied.Load() {
			return "channel_busy"
		}
	}
	if l := v.lane; l != nil {
		l.mutex.Lock()
		defer l.mutex.Unlock()
		if l.epoch != v.laneEpoch || l.active != nil || l.control != nil || len(l.slot) > 0 || len(l.diag.waiters) > 0 || l.resetting || l.retired {
			return "channel_busy"
		}
	}
	if err := h.storeRebind(m, s.gen, v); err != nil {
		outcome = "unknown"
		// A commit error is not evidence of rollback. Do not publish either
		// generation until startup checks both copies.
		if v.route != nil {
			v.route.revoked.Store(true)
		}
		if v.lane != nil {
			v.lane.parked = true
		}
		h.blockRebind(m.Channel)
		return "storage_unavailable"
	}
	outcome = "rebound"
	if old := v.route; old != nil {
		old.revoked.Store(true)
		h.retiredBindings[old.binding] = true
		h.previous[m.Binding] = append(old.priorKeys, dvcHistoryKey(h.proxy, old.binding, old.principal, old.db, m.Channel))
	}
	h.rebound[m.Binding] = true
	h.owners.mu.Lock()
	delete(h.owners.channels, key)
	h.owners.mu.Unlock()
	if reg := h.registry; reg != nil {
		b := reg.bindings[key]
		if b.database != "" {
			b.database = m.DB
			reg.bindings[key] = b
		}
		reg.endpoints[key] = storedEndpoint{m.Channel, m.DB, h.proxy, m.Binding, m.Principal}
		delete(reg.servers, m.Channel)
		if l := v.lane; l != nil {
			l.parked = true
			l.endRegistrationLocked()
			l.registration = channelRegistration{channelBinding: b}
			l.lastConnection = lastConnection{}
			if l.fileChannel {
				l.gateLocked(true, "")
			}
		}
	}
	if _, err := h.install(m, ""); err != nil {
		h.blockRebind(m.Channel)
		return "storage_unavailable"
	}
	return ""
}

func (h *dvcHub) blockRebind(name string) {
	key := strings.ToLower(name)
	if h.registry != nil {
		h.registry.obsolete.Store(key, true)
	}
	if h.blockedRebind == nil {
		h.blockedRebind = map[string]bool{}
	}
	h.blockedRebind[key] = true
	h.recordRefusal(dvcHello{Channel: name}, databaseIdentity{}, nil, "rebind", "storage_unavailable")
}

// Server-side only. Neither the proof nor the authenticated RDP tag goes to the browser.
type rebindVersion struct {
	denial                               dvcDenial
	route                                *dvcRoute
	lane                                 *lane
	routeRevision, laneEpoch, generation uint64
}

func (h *dvcHub) rebindVisible(name string) bool {
	m := h.monitor
	info, ok := m.visible()[name]
	return ok && !info.obsolete && (!m.explicitScope || m.configured[name].Connection == "rdp_dvc")
}

// Reservations are volatile. A restart before the second Hello cancels them.
// All reads and writes are under router, with registry.mu taken first if present.
func (h *dvcHub) reserved(key string, now time.Time) (rebindVersion, bool) {
	v, ok := h.reservations[key]
	if ok && now.Sub(v.denial.at) >= refusalTTL {
		delete(h.reservations, key)
		delete(h.refusals, key)
		return rebindVersion{}, false
	}
	return v, ok
}

// Caller holds registry.mu and router. No callback, network wait or form dialog
// inside the locks. Repeat after the operator preview and again on reconnect.
func (h *dvcHub) rebindState(name string, now time.Time) (rebindVersion, string) {
	key := strings.ToLower(name)
	f := h.refusals[key]
	v := rebindVersion{denial: f, route: h.routes[key], lane: h.lanes[name]}
	if f.reason != "database_mismatch" || f.plugin == (pluginTag{}) || f.challenge == "" || now.Sub(f.at) >= refusalTTL ||
		f.oldDB == "" || f.oldDB == f.id.id || h.removed[key] || h.registry.disabled(name) {
		return v, "unverified"
	}
	if r := v.route; r != nil {
		r.mu.Lock()
		busy := r.active != nil || r.ready || r.resetting || r.occupied.Load()
		unknown := r.reason == "reconciliation_required" || r.reviewID != ""
		v.routeRevision = r.revision
		r.mu.Unlock()
		if busy {
			return v, "busy"
		}
		if unknown {
			return v, "unresolved"
		}
		if r.name != name || r.db != f.oldDB || h.registry != nil && !r.matchesEndpoint() {
			return v, "changed"
		}
	} else if len(h.routes) >= maxBindings || f.transport != "file" {
		return v, "changed"
	}
	if h.retiredBindings[f.binding] {
		return v, "binding_conflict"
	}
	for _, other := range h.routes {
		if other.binding == f.binding {
			return v, "binding_conflict"
		}
	}
	if l := v.lane; l != nil {
		l.mutex.Lock()
		busy := l.retired || l.resetting || l.host != nil || l.active != nil || l.control != nil ||
			len(l.slot) != 0 || len(l.diag.waiters) != 0 || len(l.registration.forms) != 0 || l.restricted != ""
		if l.fileChannel {
			for _, form := range l.formsLocked() {
				if form.fresh(now) {
					busy = true
				}
			}
		}
		v.laneEpoch = l.epoch
		l.mutex.Unlock()
		if busy {
			return v, "busy"
		}
	}
	h.owners.mu.Lock()
	owner := h.owners.channels[key]
	h.owners.mu.Unlock()
	if owner != nil {
		owner.mu.Lock()
		v.generation = owner.generation
		busy := owner.pending != nil || len(owner.forms) > 0 || owner.draining || owner.transport != 0
		owner.mu.Unlock()
		if busy {
			return v, "busy"
		}
	}
	db := h.j.db
	if reg := h.registry; reg != nil {
		b := reg.bindings[key]
		if b.database != "" && (b.name != name || b.database != f.oldDB) || v.route == nil && (!b.file || b.database == "") {
			return v, "changed"
		}
		var pending bool
		if err := reg.j.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM http_delivery WHERE channel=?) OR
			EXISTS(SELECT 1 FROM file_channel WHERE channel=? AND target<>'') OR
			EXISTS(SELECT 1 FROM operations WHERE channel=? AND ack_pending<>0)`, name, name, name).Scan(&pending); err != nil {
			return v, "storage"
		}
		if pending || reg.hasUnresolvedDelivery(name) {
			return v, "unresolved"
		}
		if reg.cfg.RequireIdentity && f.id.source == "" {
			return v, "location"
		}
		db = reg.j.db
	}
	var home databaseHome
	err := db.QueryRow("SELECT source,location_id,generation FROM database_home WHERE database_id=?", f.id.id).Scan(&home.source, &home.location, &home.generation)
	if err != nil && err != sql.ErrNoRows {
		return v, "storage"
	}
	if err == nil && (home.source != f.id.source || home.location != f.id.location) {
		if h.registry == nil {
			return v, "location"
		}
		a, ok := h.registry.cfg.DatabaseAliases[f.id.id]
		if !ok || home.source != f.id.source || a.Generation != home.generation || a.Primary != home.location || a.Alternate != f.id.location {
			return v, "location"
		}
	}
	var pending bool
	err = h.j.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM operations WHERE channel=? AND
	(state IN ('queued','running','awaiting_approval') OR (`+dvcUnknown+`) OR ack_pending<>0))
	OR EXISTS(SELECT 1 FROM dvc_delivery d JOIN dvc_binding b ON b.binding=d.binding WHERE b.name=? AND d.digest IS NULL)`, name, name).Scan(&pending)
	if err != nil {
		return v, "storage"
	}
	if pending {
		return v, "unresolved"
	}
	return v, ""
}

func (m *proxyMonitor) manageRebind(req *http.Request, name, action, token string) (int, object) {
	h := m.dvc
	if h == nil || !validChannel.MatchString(name) {
		return 404, nil
	}
	if h.registry != nil {
		h.registry.mu.Lock()
		defer h.registry.mu.Unlock()
	}
	h.router.Lock()
	defer h.router.Unlock()
	m.auth.Lock()
	defer m.auth.Unlock()
	if !m.canManage() || !m.authorizedLocked(req) {
		return 401, nil
	}
	if !h.rebindVisible(name) {
		return 404, nil
	}
	key, now := strings.ToLower(name), time.Now()
	held, waiting := h.reserved(key, now)
	for id, p := range m.previews {
		if !now.Before(p.expires) {
			delete(m.previews, id)
		}
	}
	var p actionPreview
	if token != "" {
		p = m.previews[token]
		delete(m.previews, token)
		if p.channel != name || p.action != action || req.Context().Err() != nil {
			return 409, nil
		}
	}
	var v rebindVersion
	if action == "cancel-rebind" {
		if !waiting {
			return 409, nil
		}
		v = held
	} else {
		var why string
		v, why = h.rebindState(name, now)
		if waiting || why != "" {
			return 409, object{"blocked": why}
		}
	}
	if token == "" {
		if len(m.previews) >= 64 {
			return 429, nil
		}
		if m.previews == nil {
			m.previews = make(map[string]actionPreview)
		}
		token = rand.Text()
		m.previews[token] = actionPreview{action: action, channel: name, expires: now.Add(2 * time.Minute), state: actionState{Rebind: v}}
		return 200, object{"confirmation": token, "channel": name, "candidate": v.denial.view(), "expires": v.denial.at.Add(refusalTTL).UTC()}
	}
	if p.state.Rebind != v {
		return 409, nil
	}
	outcome := "waiting_form"
	if waiting {
		outcome = "cancelled"
	}
	if _, err := m.history.db.ExecContext(req.Context(), `INSERT INTO channel_actions(started,channel,action,forms,queued,awaiting,outcome)
	 VALUES(?,?,?,0,0,0,?)`, now.UnixNano(), name, action, outcome); err != nil {
		return 503, nil
	}
	if waiting {
		delete(h.reservations, key)
		delete(h.refusals, key)
	} else {
		if h.reservations == nil {
			h.reservations = make(map[string]rebindVersion)
		}
		h.reservations[key] = v
	}
	return 200, object{"outcome": outcome}
}
