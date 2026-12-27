package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Only an explicitly shared, independently confirmed service may outlive a
// transport. A second debugger cannot be attached while a transfer is pending.
type profileRoute struct {
	channel         string
	lease           *formLease
	config          httpDebugConfig
	number          int
	client, session uuid.UUID
}

type profileTransfer struct {
	from    profileRoute
	scope   string
	ready   chan struct{}
	waiting localDebugger
}

var errProfileRecovery = errors.New("active measurement unavailable or recovery not authorized")

func (p *profileStore) hasTransfer(channel string) bool {
	if p == nil {
		return false
	}
	_, busy := p.transfers.Load(channel)
	return busy
}

func (t *profileTransfer) mayTransferTo(to profileRoute) bool {
	from := t.from
	return to.lease != nil && from.channel == to.channel && from.config == to.config && from.number == to.number &&
		from.lease.owner == to.lease.owner && from.lease.instance == to.lease.instance && from.lease != to.lease &&
		!from.lease.current() && to.lease.current()
}

// 1C refuses attachDebugUI ("ibInDebug") while the original debugger is
// measuring. Ask that same UI to confirm the client, only after the new
// registration proves the same form, local service and owner credential.
// The UI ID stays on loopback and is never sent through the new file relay.
func (p *profileStore) pendingClient(ctx context.Context, to profileRoute, key [32]byte) (dbgsTarget, bool) {
	item, ok := p.transfers.Load(to.channel)
	if !ok || key == [32]byte{} || p.closing.Load() {
		return dbgsTarget{}, false
	}
	t := item.(*profileTransfer)
	if !t.mayTransferTo(to) || t.scope != to.config.profileScope(to.channel, t.from.client, t.from.session, "", key) {
		return dbgsTarget{}, false
	}
	select {
	case <-ctx.Done():
		return dbgsTarget{}, false
	case <-t.ready:
	}
	w := &t.waiting
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.session == nil || subtle.ConstantTimeCompare(w.recovery[:], key[:]) != 1 ||
		!time.Now().Before(w.session.measure.meta.Deadline) {
		return dbgsTarget{}, false
	}
	client, err := w.session.findTarget(ctx, to.number, debugTargetOptions{})
	if err != nil || client.ID != t.from.client.String() || !strings.EqualFold(client.SessionID, t.from.session.String()) ||
		!strings.EqualFold(client.BaseID, to.config.InfobaseID) || !to.lease.current() ||
		!time.Now().Before(w.session.measure.meta.Deadline) {
		return dbgsTarget{}, false
	}
	return client, true
}

func (p *profileStore) pendingStatus(ctx context.Context, route profileRoute, key [32]byte, raw json.RawMessage, pin func(dbgsTarget) error) object {
	var args object
	if len(raw) == 0 || json.Unmarshal(raw, &args) == nil && len(args) == 0 {
		if target, ok := p.pendingClient(ctx, route, key); ok && pin(target) == nil {
			return object{"available": true, "attached": false, "target": target}
		}
	}
	return object{"available": false, "reason": errProfileRecovery.Error()}
}

func (d *localDebugger) beginTransfer(scope string, key [32]byte) error {
	if d.transferRoute == nil || key == [32]byte{} {
		return nil
	}
	route, ok := d.transferRoute()
	if !ok || d.profiles.closing.Load() ||
		route.config.profileScope(route.channel, route.client, route.session, "", key) != scope {
		return errProfileRecovery
	}
	t := &profileTransfer{from: route, scope: scope, ready: make(chan struct{})}
	if _, busy := d.profiles.transfers.LoadOrStore(route.channel, t); busy {
		return errors.New("a measurement is already active on this channel")
	}
	d.transfer = t
	return nil
}

func (d *localDebugger) endTransfer() {
	if t := d.transfer; t != nil {
		d.transfer = nil
		d.profiles.transfers.CompareAndDelete(t.from.channel, t)
		close(t.ready)
	}
}

// Caller holds the old debugger mutex. Transfer the existing debug UI and
// deadline, never a request to attach again or to start a second measurement.
func (d *localDebugger) parkMeasurement() bool {
	t := d.transfer
	if t == nil || d.session == nil || d.session.measure == nil || !d.session.measure.active ||
		d.timer == nil || t.from.lease.current() {
		return false
	}
	w := &t.waiting
	w.mu.Lock()
	defer w.mu.Unlock()
	if d.profiles.closing.Load() {
		return false
	}
	d.cancelTimer()
	w.session, w.profiles, w.profileChannel, w.recovery, w.parked = d.session, d.profiles, d.profileChannel, d.recovery, t
	d.session, d.owner, d.transfer = nil, "", nil
	// No command can go to the expired file worker. Use only the configured
	// loopback service, keeping the old idOfDebuggerUI and infobase alias.
	client := newDBGSClient(t.from.config.Port)
	client.alias = w.session.client.alias
	client.clusterServer = w.session.client.clusterServer
	w.session.client.http.CloseIdleConnections()
	w.session.client = client
	w.onTimeout = func() {
		client.http.CloseIdleConnections()
		w.profiles.transfers.CompareAndDelete(t.from.channel, t)
	}
	w.schedule(w.session.measure)
	close(t.ready)
	return true
}

// Verify the exact client and, for a joint or server measurement, every
// measured target. Matching a session number alone cannot authorize recovery.
func (t *profileTransfer) targetsMatch(ctx context.Context, s *dbgsSession) bool {
	targets, err := s.targets(ctx)
	if err != nil {
		return false
	}
	route := t.from
	var clients int
	for _, v := range targets {
		if v.Number == route.number && (v.Type == "Client" || v.Type == "ManagedClient") {
			clients++
			if !strings.EqualFold(v.ID, route.client.String()) || !strings.EqualFold(v.SessionID, route.session.String()) ||
				!strings.EqualFold(v.BaseID, route.config.InfobaseID) {
				return false
			}
		}
	}
	if clients != 1 {
		return false
	}
	for _, want := range s.measure.targets {
		count := 0
		for _, v := range targets {
			if v.Number == route.number && v.Type == want.Type && strings.EqualFold(v.SessionID, route.session.String()) &&
				strings.EqualFold(v.BaseID, route.config.InfobaseID) {
				if !strings.EqualFold(v.ID, want.ID) {
					return false
				}
				count++
			}
		}
		if count != 1 {
			return false
		}
	}
	return true
}

func (d *localDebugger) reclaimMeasurement(ctx context.Context, owner, scope, id string, key [32]byte) (any, error) {
	if d.transferRoute == nil || d.session != nil || key == [32]byte{} {
		return nil, errProfileRecovery
	}
	to, ok := d.transferRoute()
	if !ok {
		return nil, errProfileRecovery
	}
	item, found := d.profiles.transfers.Load(to.channel)
	if !found {
		return nil, errProfileRecovery
	}
	t := item.(*profileTransfer)
	from := t.from
	if t.scope != scope || !t.mayTransferTo(to) || from.client != to.client || from.session != to.session {
		return nil, errProfileRecovery
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.ready:
	}
	// The timer and all claimants serialize on the same detached owner.
	w := &t.waiting
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.session == nil || subtle.ConstantTimeCompare(w.recovery[:], key[:]) != 1 {
		return nil, errProfileRecovery
	}
	m := w.session.measure
	if !m.active || m.id != id || !time.Now().Before(m.meta.Deadline) || !t.targetsMatch(ctx, w.session) {
		return nil, errProfileRecovery
	}
	next := &profileTransfer{from: to, scope: scope, ready: make(chan struct{})}
	if current, valid := d.transferRoute(); !valid || current != to || d.profiles.closing.Load() ||
		ctx.Err() != nil || !time.Now().Before(m.meta.Deadline) || !d.profiles.transfers.CompareAndSwap(to.channel, t, next) {
		return nil, errProfileRecovery
	}
	w.cancelTimer()
	d.transfer, d.session, d.profileChannel, d.recovery, d.owner = next, w.session, scope, key, owner
	w.session = nil
	d.schedule(m)
	return m.meta, nil
}

// The journal remains open until all parked measurements have been settled.
// Attached debuggers follow their existing registry shutdown path.
func (p *profileStore) closeTransfers() {
	p.closing.Store(true)
	p.transfers.Range(func(_, item any) bool {
		w := &item.(*profileTransfer).waiting
		w.mu.Lock()
		if w.session != nil {
			w.finishProfile("shutdown")
			w.release()
			w.onTimeout()
		}
		w.mu.Unlock()
		return true
	})
}
