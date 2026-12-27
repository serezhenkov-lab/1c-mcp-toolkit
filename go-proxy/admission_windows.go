package main

import (
	"context"
	"slices"
	"strconv"
	"time"
)

// Before durable acceptance, a closed client owns no pending command. A
// lookup-only slot has no start deadline and retains the queue's denial.
func admissionFailure(caller context.Context, denial string) string {
	if caller.Err() != nil {
		return "timeout"
	}
	if denial != "" {
		return denial
	}
	return startExpired
}

// An offered HTTP job still counts against the queue until a poll takes it.
// A dispatched job has its own slot. Keep the queue bounded even when a
// journal writer is busy and has not yet committed the new operation ID.
const (
	maxQueuedCommands = 16
	startBudget       = 180 * time.Second
	admissionWait     = 5 * time.Second // DVC queue wait and lookup-only slot
	startExpired      = "start_deadline_exceeded"
	queueFull         = "channel_queue_full"
)

func (l *lane) queuedLocked() int {
	n := len(l.diag.waiters) + l.pendingAdmissions
	for _, cmd := range []*job{l.active, l.control} {
		if cmd != nil && !cmd.dispatched {
			n++
		}
	}
	return n
}

func (l *lane) contactExpiredLocked(now time.Time) bool {
	if l.registration.database != "" {
		for _, f := range l.registration.forms {
			if now.Sub(f.seen) < registrationTTL {
				return false
			}
		}
		return true
	}
	// An unregistered legacy file channel does not require a heartbeat.
	return !l.fileChannel && !l.lastSeen.IsZero() && now.Sub(l.lastSeen) >= registrationTTL
}

func (l *lane) dispatchReadinessLocked(now time.Time) string {
	switch {
	case l.resetting || l.blocked || l.restricted != "" || l.pendingHTTP != "" && l.findLocked(l.pendingHTTP) == nil:
		return "reconciliation_required"
	case l.retired || l.parked || l.hostReleased || !l.available.Load() || l.contactExpiredLocked(now):
		return "consumer_unavailable"
	case l.queuedLocked() >= maxQueuedCommands:
		return queueFull
	case l.active != nil || l.control != nil:
		return "channel_busy"
	}
	return ""
}

// Capture all eligible forms of the original registration. A new attempt
// by the same instance gets a new receipt even if the route did not change.
func (l *lane) admit(cmd *job) string {
	cmd.deadline = time.Now().Add(startBudget)
	l.mutex.Lock()
	defer l.mutex.Unlock()
	now := time.Now()
	cmd.epoch = l.epoch
	if reason := l.permissionLocked(cmd.tool, cmd.args, now); reason != "" {
		return reason
	}
	if l.queuedLocked() >= maxQueuedCommands {
		return queueFull
	}
	if l.registration.database != "" {
		cmd.forms = make(map[string]string)
		for instance, form := range l.registration.forms {
			if now.Sub(form.seen) < registrationTTL {
				cmd.forms[instance] = form.receipt
			}
		}
	}
	cmd.admitted = true
	l.pendingAdmissions++
	return ""
}

func (l *lane) releaseAdmissionLocked(cmd *job) {
	if cmd.admitted {
		cmd.admitted = false
		l.pendingAdmissions--
	}
}

func (l *lane) targetPresentLocked(cmd *job, now time.Time) bool {
	if cmd.forms == nil {
		return true
	}
	present := false
	for instance, f := range l.registration.forms {
		if now.Sub(f.seen) >= registrationTTL {
			continue
		}
		if receipt, ok := cmd.forms[instance]; ok && receipt != "" && receipt == f.receipt {
			present = true
		} else if l.fileChannel {
			// In contrast to HTTP the file offer cannot select one of the
			// current pollers. A newly joined instance could win the claim.
			return false
		}
	}
	return present
}

func (j *journal) expireUnsentHTTP(name, id, receipt string) error {
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if receipt != "" {
		if err = requireTransition(tx.Exec("DELETE FROM http_delivery WHERE channel=? COLLATE BINARY AND operation=? AND receipt=?", name, id, digest([]byte(receipt)))); err != nil {
			return err
		}
	}
	if err = requireTransition(tx.Exec("UPDATE operations SET state='failed',error_code=?,reserve_bytes=0,updated=unixepoch('subsec') WHERE id=? AND channel=? AND state='running'", startExpired, id, name)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *dvcSession) prepareDispatch(c *dvcCall) ([]byte, string) {
	s.route.mu.Lock()
	current := !s.route.resetting && s.route.active == s && c.key.Origin == s.gen
	s.route.mu.Unlock()
	if !current || s.lease != nil && !s.lease.current() {
		return nil, "not_dispatched"
	}
	if slices.Contains(dvcControls, c.tool) && !s.route.credentialValid() {
		return nil, "not_dispatched"
	}
	ms := time.Until(c.deadline).Milliseconds()
	if ms < 1 {
		return nil, startExpired
	}
	packet := append(c.command[:len(c.command)-1], `,"start_ms":`...)
	packet = strconv.AppendInt(packet, ms, 10)
	return append(packet, '}'), ""
}

// The event loop alone can prove no byte was offered to the terminal. Retain
// the original binding for key lookup. The empty marker is neither a pending
// delivery (NULL) nor proof of a saved result (64 hexadecimal characters).
func (s *dvcSession) cancelUnsent(c *dvcCall, why string) error {
	tx, err := s.route.h.j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	k := c.key
	if err = requireTransition(tx.Exec("UPDATE dvc_delivery SET digest='' WHERE operation=? AND binding=? AND delivery=? AND origin=? AND digest IS NULL",
		k.Operation, s.route.binding, k.Delivery, k.Origin)); err != nil {
		return err
	}
	if err = requireTransition(tx.Exec("UPDATE operations SET state='failed',error_code=?,reserve_bytes=0,expires=CASE WHEN internal_read=1 THEN unixepoch('subsec')+86400 END,updated=unixepoch('subsec') WHERE id=? AND state='queued'", why, k.Operation)); err != nil {
		return err
	}
	return tx.Commit()
}
