package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"time"
)

// The transport supplies a short atomic admission step, never a wait for 1C.
// Callbacks run under lane.mutex or dvcRoute.mu. Delete must guard the file version
// at replacement, since an external editor does not take the lane lock.
type channelAction struct {
	startLocked func(*lane, string) func() string
	applyLocked func(*lane, string) bool
	// DVC command ownership lives in the wire loop. Require its synchronized
	// revision instead of reading dvcSession.current from an HTTP goroutine.
	dvcVersionLocked func(*dvcRoute) (string, bool)
	dvcResetLocked   func(*dvcRoute) bool
	dvcReviewLocked  func(*dvcRoute, string) bool
}

type actionTarget struct {
	*lane
	route *dvcRoute
}

func (t actionTarget) lock() *sync.Mutex {
	if t.route != nil {
		return &t.route.mu
	}
	return &t.lane.mutex
}
func (t actionTarget) channelName() string {
	if t.route != nil {
		return t.route.name
	}
	return t.lane.name
}

func (m *proxyMonitor) configVersion(action string) (string, bool) {
	if action != "delete" {
		return "", true
	}
	if plain(m.configPath, false) != nil {
		return "", false
	}
	b, err := readBytes(m.configPath, 4<<20)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), true
}

func (m *proxyMonitor) canManage() bool {
	return m.management && (!m.usePassword || m.password != nil) && m.history != nil && m.history.db != nil
}

func (a channelAction) available(action string, l *lane) bool {
	if a.applyLocked == nil && a.startLocked == nil {
		return false
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.manageableLocked(action, time.Now())
}

func (l *lane) manageableLocked(action string, now time.Time) bool {
	return !l.retired && !l.parked && !l.resetting && l.host == nil && !l.hostReleased && l.registration.available(now) && (action != "delete" || !l.registration.dynamic)
}

type commandVersion struct {
	ID, Stage, Role string
	Dispatched      bool
	Epoch           uint64
}
type actionState struct {
	Rebind                                rebindVersion
	Operation                             string
	RouteGeneration                       uint64
	Database, FileVersion, Session, Label string
	Dynamic, File                         bool
	Epoch                                 uint64
	Generation, Revision                  int64
	Forms, Bases                          []string
	Jobs                                  map[commandVersion]int
	Records                               []commandVersion
	Queued, Awaiting                      int
}
type actionPreview struct {
	target          actionTarget
	action, channel string
	expires         time.Time
	state           actionState
}

func (m *proxyMonitor) stateLocked(t actionTarget, action string, now time.Time) (actionState, bool) {
	if r := t.route; r != nil {
		a := m.actions[action]
		if action == "reconcile" && a.dvcReviewLocked != nil && r.active == nil {
			id := r.reviewableLocked()
			// Keep the protected binding in the one-time server-side preview.
			// The operator receives only the operation ID and local label.
			return actionState{Session: r.binding, RouteGeneration: r.revision, Operation: id, Label: m.databaseLabels[r.db]}, dvcUUID(id)
		}
		if action != "reset" || a.dvcResetLocked == nil || a.dvcVersionLocked == nil {
			return actionState{}, false
		}
		v, ok := a.dvcVersionLocked(r)
		s := actionState{Session: v, Label: m.databaseLabels[r.db]}
		if r.active != nil {
			s.Forms = []string{r.active.gen}
			if name, _ := r.active.monitorFields["base"].(string); name != "" {
				s.Bases = []string{name}
			}
		}
		if r.occupied.Load() {
			s.Awaiting = 1
		}
		return s, ok && v != ""
	}
	l := t.lane
	s := actionState{Database: l.registration.database, Dynamic: l.registration.dynamic, File: l.fileChannel,
		Epoch: l.epoch, RouteGeneration: l.registration.route.generation, Generation: l.diag.generation, Revision: l.diag.revision, Session: l.directory, Jobs: map[commandVersion]int{}}
	if !l.manageableLocked(action, now) {
		return s, false
	}
	if action == "delete" && m.removal != nil && m.removal.reasonLocked(l) != "" {
		return s, false
	}
	s.Label = m.databaseLabels[s.Database]
	add := func(id, attempt string, fields object) {
		s.Forms = append(s.Forms, id+"/"+attempt)
		if name, _ := fields["base"].(string); name != "" {
			s.Bases = append(s.Bases, name)
		}
	}
	switch {
	case l.fileChannel:
		for id, f := range l.formsLocked() {
			if f.fresh(now) {
				add(id, f.monitor.attempt, f.monitor.fields)
			}
		}
	case s.Database != "":
		for id, f := range l.registration.forms {
			if now.Sub(f.seen) < registrationTTL {
				add(id, f.attempt, f.monitor.fields)
			}
		}
	case !l.lastSeen.IsZero() && now.Sub(l.lastSeen) < registrationTTL:
		add(l.httpReport.instance, l.httpDetails.attempt, l.httpDetails.fields)
	}
	slices.Sort(s.Forms)
	slices.Sort(s.Bases)
	s.Bases = slices.Compact(s.Bases)
	for _, d := range l.diag.records {
		s.Records = append(s.Records, commandVersion{ID: d.sid + "/" + d.id, Stage: d.state, Role: d.role})
	}
	for j := range l.diag.waiters {
		s.Jobs[commandVersion{ID: j.id, Role: "queued"}]++
	}
	for role, j := range map[string]*job{"active": l.active, "control": l.control} {
		if j != nil {
			s.Jobs[commandVersion{j.id, j.stage, role, j.dispatched, j.epoch}]++
		}
	}
	status := l.statusLocked()
	s.Queued, _ = status["queued_count"].(int)
	s.Awaiting, _ = status["awaiting_result_count"].(int)
	return s, true
}

func (m *proxyMonitor) manage(w http.ResponseWriter, r *http.Request, action string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(405)
		return
	}
	if !m.canManage() || r.Header.Get("Origin") != "http://"+m.host || (m.usePassword && len(r.Header.Values("Authorization")) != 1) || r.Header.Get("Content-Type") != "application/json" || r.URL.RawQuery != "" {
		w.WriteHeader(403)
		return
	}
	if !m.authorized(r) {
		w.WriteHeader(401)
		return
	}
	var req struct {
		Channel      string
		Confirmation string
		Operation    string `json:"operation_id"`
		Stopped      bool   `json:"execution_stopped"`
		Verified     bool   `json:"data_verified"`
		Unknown      bool   `json:"outcome_unknown"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.Channel == "" {
		w.WriteHeader(400)
		return
	}
	if action == "rebind" || action == "cancel-rebind" {
		if req.Operation != "" || req.Stopped || req.Unknown || req.Verified != (action == "rebind" && req.Confirmation != "") {
			w.WriteHeader(400)
			return
		}
		code, result := m.manageRebind(r, req.Channel, action, req.Confirmation)
		writeJSON(w, code, result)
		return
	}
	if (action != "reconcile" || req.Confirmation == "") && (req.Operation != "" || req.Stopped || req.Verified || req.Unknown) {
		w.WriteHeader(400)
		return
	}
	info, ok := m.visible()[req.Channel]
	if !ok || info.obsolete {
		w.WriteHeader(404)
		return
	}
	target := actionTarget{route: info.dvc}
	a := m.actions[action]
	if target.route == nil {
		target.lane = m.lookup(req.Channel)
		if target.lane == nil || !a.available(action, target.lane) {
			w.WriteHeader(404)
			return
		}
	} else if action == "reconcile" {
		if a.dvcReviewLocked == nil {
			w.WriteHeader(404)
			return
		}
	} else if action != "reset" || a.dvcResetLocked == nil || a.dvcVersionLocked == nil {
		w.WriteHeader(404)
		return
	}
	if target.channelName() != req.Channel {
		w.WriteHeader(404)
		return
	}
	if req.Confirmation == "" {
		token, state, code := m.preview(r, target, action)
		if code != 200 {
			w.WriteHeader(code)
			return
		}
		if action == "reconcile" {
			writeJSON(w, 200, object{"confirmation": token, "channel": req.Channel, "database_label": state.Label, "operation_id": state.Operation})
			return
		}
		writeJSON(w, 200, object{"confirmation": token, "channel": req.Channel, "database_label": state.Label, "database_id": state.Database,
			"bases": state.Bases, "forms": len(state.Forms), "queued": state.Queued, "awaiting": state.Awaiting, "auto_register": m.autoRegister})
		return
	}
	m.auth.Lock()
	p, found := m.previews[req.Confirmation]
	valid := m.authorizedLocked(r)
	if valid && found {
		delete(m.previews, req.Confirmation)
	}
	m.auth.Unlock()
	if !valid {
		w.WriteHeader(401)
		return
	}
	if !found || p.target != target || p.action != action || p.channel != req.Channel || !time.Now().Before(p.expires) {
		w.WriteHeader(409)
		return
	}
	if action == "reconcile" && (!req.Stopped || !req.Verified || !req.Unknown || req.Operation != p.state.Operation) {
		w.WriteHeader(409)
		return
	}
	// Persist intent before admitting a change. Neither SQL nor response writes
	// hold the channel lock. An interrupted action remains unknown, never replayed.
	db := m.history.db
	res, err := db.ExecContext(r.Context(), "INSERT INTO channel_actions(started,channel,action,forms,queued,awaiting,outcome) VALUES(?,?,?,?,?,?,'pending')", time.Now().UnixNano(), p.channel, action, len(p.state.Forms), p.state.Queued, p.state.Awaiting)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	id, err := res.LastInsertId()
	if err != nil {
		w.WriteHeader(503)
		return
	}
	code, outcome := m.admit(r, p)
	if _, err = db.Exec("UPDATE channel_actions SET outcome=? WHERE id=?", outcome, id); err != nil {
		w.WriteHeader(503)
		return
	}
	writeJSON(w, code, object{"outcome": outcome})
}

func (m *proxyMonitor) preview(r *http.Request, l actionTarget, action string) (string, actionState, int) {
	version, readable := m.configVersion(action)
	if !readable {
		return "", actionState{}, 409
	}
	l.lock().Lock()
	defer l.lock().Unlock()
	m.auth.Lock()
	defer m.auth.Unlock()
	now := time.Now()
	if !m.authorizedLocked(r) {
		return "", actionState{}, 401
	}
	if info, ok := m.visible()[l.channelName()]; !ok || info.obsolete || info.dvc != l.route {
		return "", actionState{}, 404
	}
	for id, p := range m.previews {
		if !now.Before(p.expires) {
			delete(m.previews, id)
		}
	}
	if len(m.previews) >= 64 {
		return "", actionState{}, 429
	}
	s, ok := m.stateLocked(l, action, now)
	s.FileVersion = version
	if !ok {
		return "", s, 409
	}
	if m.previews == nil {
		m.previews = make(map[string]actionPreview)
	}
	token := rand.Text()
	m.previews[token] = actionPreview{l, action, l.channelName(), now.Add(2 * time.Minute), s}
	return token, s, 200
}

func (m *proxyMonitor) admit(r *http.Request, p actionPreview) (int, string) {
	l := p.target
	if l.route == nil && m.lookup(p.channel) != l.lane {
		return 409, "stale"
	}
	version, readable := m.configVersion(p.action)
	if !readable {
		return 409, "stale"
	}
	if l.lane != nil {
		if !l.owner.TryLock() {
			return 409, "busy"
		}
		defer l.owner.Unlock()
	}
	var finish func() string
	code, outcome := func() (int, string) {
		l.lock().Lock()
		defer l.lock().Unlock()
		m.auth.Lock()
		defer m.auth.Unlock()
		if !m.authorizedLocked(r) {
			return 401, "expired"
		}
		info, visible := m.visible()[p.channel]
		if !m.canManage() || !visible || info.obsolete || info.dvc != l.route {
			return 403, "denied"
		}
		now := time.Now()
		s, ok := m.stateLocked(l, p.action, now)
		s.FileVersion = version
		if !ok || !now.Before(p.expires) || !reflect.DeepEqual(s, p.state) || r.Context().Err() != nil {
			return 409, "stale"
		}
		if l.route != nil {
			if p.action == "reconcile" {
				if !m.actions[p.action].dvcReviewLocked(l.route, s.Operation) {
					return 409, "rejected"
				}
				return 200, "reviewed"
			}
			if !m.actions[p.action].dvcResetLocked(l.route) {
				return 409, "rejected"
			}
		} else if start := m.actions[p.action].startLocked; start != nil {
			finish = start(l.lane, s.FileVersion)
			if finish == nil {
				return 409, "rejected"
			}
		} else if !m.actions[p.action].applyLocked(l.lane, s.FileVersion) {
			return 409, "rejected"
		}
		return 200, "accepted"
	}()
	if finish != nil {
		outcome = finish()
	}
	return code, outcome
}
