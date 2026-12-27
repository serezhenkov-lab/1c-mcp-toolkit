package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Keep only the proof established by a file debug_status or debug_attach.
// History lookups never enqueue an implicit _debug_file_bind in the form.
type fileProfileTarget struct {
	lease           *formLease
	epoch           uint64
	number          int
	target, session uuid.UUID
}

func (d *fileDebugger) profileLeaseLocked(cleanup bool) *formLease {
	l := d.lane
	if !l.fileChannel || l.retired || l.parked || l.resetting || l.blocked || l.restricted != "" ||
		l.host != nil || l.hostReleased || l.registration.database != d.profileConfig.DatabaseID ||
		len(l.registration.forms) != 1 || l.registration.route.transport != routeFile {
		return nil
	}
	for id, f := range l.registration.forms {
		if f.lease != nil && f.lease.instance == id && f.attempt == f.lease.attempt &&
			l.registration.route == f.lease.stamp() && f.lease.current() &&
			(cleanup || time.Since(f.seen) < registrationTTL) {
			return f.lease
		}
	}
	return nil
}

func (d *fileDebugger) validProfileTarget(p fileProfileTarget, cleanup bool) bool {
	d.lane.mutex.Lock()
	defer d.lane.mutex.Unlock()
	return p.lease != nil && p.epoch == d.lane.epoch && p.lease == d.profileLeaseLocked(cleanup)
}

// Called from findTarget, including when a server context is selected.
// Pin the client identity for this registration, never just a session number.
func (d *fileDebugger) pinProfileTarget(t dbgsTarget) error {
	id, e1 := uuid.Parse(t.ID)
	session, e2 := uuid.Parse(t.SessionID)
	next := fileProfileTarget{d.binding.lease, d.binding.epoch, t.Number, id, session}
	old := d.profileTarget
	if e1 != nil || e2 != nil || id == uuid.Nil || session == uuid.Nil ||
		!strings.EqualFold(t.BaseID, d.profileConfig.InfobaseID) || t.Number != d.number ||
		old.lease == next.lease && old.epoch == next.epoch && old != next ||
		!d.validProfileTarget(next, false) {
		// If the same file lease reports a different client, invalidate its
		// previous proof until the form registers again.
		d.profileTarget = fileProfileTarget{lease: next.lease, epoch: next.epoch}
		return errors.New("dbgs target does not match this file registration")
	}
	d.profileTarget = next
	return nil
}

// A file channel may terminate on another machine. The local dbgs selected
// by the administrator must independently confirm the exact client observed
// over the file relay. No key, alias or endpoint comes from tool arguments.
func (d *fileDebugger) sharedProfileScope(ctx context.Context, owner, name string, key [32]byte) (string, error) {
	if d.profiles == nil {
		return "", errors.New("profile journal unavailable")
	}
	p := d.profileTarget
	cleanup := d.session != nil && d.owner == owner && d.session.measure != nil &&
		(name == "debug_measure_stop" || name == "debug_measure_clear")
	if p.target == uuid.Nil || !d.validProfileTarget(p, cleanup) {
		return "", errors.New("confirm this file registration with debug_status or debug_attach first")
	}
	// The owner must be able to stop even during an outage. callBound still
	// checks the original scope, owner and measurement before taking action.
	if !cleanup {
		local := localDebugger{client: newDBGSClient(d.profileConfig.Port)}
		defer local.client.http.CloseIdleConnections()
		var t dbgsTarget
		if d.session != nil {
			// A target attached to this debugger may be hidden from a new
			// debug UI. Query the configured service with the existing UI ID.
			probe := dbgsSession{client: local.client, debugger: d.session.debugger}
			probe.client.alias = d.session.client.alias
			var err error
			t, err = probe.findTarget(ctx, p.number, debugTargetOptions{})
			if err != nil {
				return "", errors.New("attached profile target unavailable on configured dbgs")
			}
		} else if d.profiles.hasTransfer(d.lane.name) {
			route := profileRoute{channel: d.lane.name, lease: p.lease, config: d.profileConfig, number: p.number}
			t, _ = d.profiles.pendingClient(ctx, route, key)
		} else {
			status := local.embeddedStatus(ctx, owner, p.number, debugTargetOptions{})
			t, _ = status["target"].(dbgsTarget)
		}
		if t.ID != p.target.String() || !strings.EqualFold(t.SessionID, p.session.String()) ||
			!strings.EqualFold(t.BaseID, d.profileConfig.InfobaseID) || !d.validProfileTarget(p, false) {
			return "", errors.New("shared profile target unavailable or changed")
		}
	}
	return d.profileConfig.profileScope(d.lane.name, p.target, p.session, owner, key), nil
}
