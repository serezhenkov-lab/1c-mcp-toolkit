package main

import (
	"database/sql"
	"errors"
)

// A review is permission to finish reconciling this delivery, never an ACK,
// an execution result or permission to reissue the original request.
const dvcReviewSchema = `
 CREATE TABLE IF NOT EXISTS dvc_review (
 operation TEXT PRIMARY KEY, binding TEXT NOT NULL, delivery TEXT NOT NULL,
 origin TEXT NOT NULL, fingerprint TEXT NOT NULL, reviewed_at INTEGER NOT NULL,
 closed_at INTEGER);
 CREATE INDEX IF NOT EXISTS dvc_unresolved ON operations(channel) WHERE state='unknown';
 CREATE INDEX IF NOT EXISTS dvc_ack_wait ON operations(channel) WHERE ack_pending=1;`

// A previous version still sees state=unknown and blocks, even after review.
// The original delivery remains in the binding and request-key lookup paths.
const dvcUnknown = "state='unknown' AND error_code IS NOT 'reconciled_unknown'"

var errDVCUnresolved = errors.New("another DVC delivery needs reconciliation")

func (r *dvcRoute) refreshReviewLocked() error {
	r.reviewID = ""
	var id string
	err := r.h.j.db.QueryRow(`SELECT o.id FROM operations o JOIN dvc_delivery d ON d.operation=o.id
 WHERE o.channel=? AND d.binding=? AND `+dvcUnknown+`
 AND NOT EXISTS(SELECT 1 FROM dvc_review v WHERE v.operation=o.id)
 AND (d.digest IS NULL OR length(d.digest)=64) LIMIT 1`, r.name, r.binding).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	r.reviewID = id
	r.reason = "reconciliation_required"
	return nil
}

func (r *dvcRoute) reviewableLocked() string {
	if r.active != nil || r.occupied.Load() || r.resetting || !dvcUUID(r.reviewID) {
		return ""
	}
	return r.reviewID
}

func (r *dvcRoute) reviewLocked(id string) bool {
	if id == "" || r.reviewableLocked() != id || r.h.owners.localActive(r.name) || r.h.registry != nil && !r.matchesEndpoint() {
		return false
	}
	// Check the persisted binding and generation's delivery again under the same
	// route lock as attach/release. Never hold a transaction while waiting for UI.
	if requireTransition(r.h.j.db.Exec(`INSERT INTO dvc_review(operation,binding,delivery,origin,fingerprint,reviewed_at)
 SELECT o.id,d.binding,d.delivery,d.origin,o.fingerprint,unixepoch()
 FROM operations o JOIN dvc_delivery d ON d.operation=o.id JOIN dvc_binding b ON b.binding=d.binding
 WHERE o.id=? AND o.channel=? AND b.name=? COLLATE BINARY AND b.binding=? AND b.db=? AND b.principal=?
 AND b.bound=1 AND `+dvcUnknown+` AND (d.digest IS NULL OR length(d.digest)=64)`,
		id, r.name, r.name, r.binding, r.db, r.principal)) != nil {
		return false
	}
	r.reviewID = ""
	r.reason = "consumer_unavailable"
	r.revision++
	return true
}

// Review alone does not free the channel. First the same terminal has to
// report its pending key and the absence of a body, or reconnect with an
// empty profile queue. A retained body always uses normal Resume and ACK.
func (s *dvcSession) reviewed(k dvcKey) bool {
	if !s.recovery {
		return false
	}
	var ok int
	return s.route.h.j.db.QueryRow(`SELECT 1 FROM dvc_review
 WHERE binding=? AND operation=? AND delivery=? AND origin=? AND fingerprint=? AND closed_at IS NULL`,
		s.route.binding, k.Operation, k.Delivery, k.Origin, k.FP).Scan(&ok) == nil
}

func (s *dvcSession) reconcileMissing(m dvcMessage) bool {
	if s.current == nil || s.current.key != m.dvcKey || s.current.ctx != nil || m.Digest != "" || !s.reviewed(m.dvcKey) {
		return false
	}
	if err := s.w.send(dReconciled, struct {
		Generation string `json:"generation"`
		dvcKey
	}{s.gen, m.dvcKey}); err != nil {
		return false
	}
	s.reviewedKey = &s.current.key
	s.current = nil
	return s.signal(dSynced) == nil
}

// Ready follows durable removal on the peer. A lost Reconciled or Ready
// leaves the original delivery pending and the review reusable on reconnect.
func (s *dvcSession) confirmReady() error {
	r := s.route
	tx, err := r.h.j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if k := s.reviewedKey; k != nil {
		if err = requireTransition(tx.Exec(`UPDATE dvc_review SET closed_at=unixepoch()
 WHERE binding=? AND operation=? AND delivery=? AND origin=? AND fingerprint=? AND closed_at IS NULL`,
			r.binding, k.Operation, k.Delivery, k.Origin, k.FP)); err != nil {
			return err
		}
		// This non-digest marker releases the unique pending slot. It cannot
		// match a wire digest or trigger an ACK for an unknown execution.
		if err = requireTransition(tx.Exec(`UPDATE dvc_delivery SET digest=coalesce(digest,'reviewed_no_result')
 WHERE binding=? AND operation=? AND delivery=? AND origin=?`, r.binding, k.Operation, k.Delivery, k.Origin)); err != nil {
			return err
		}
		if err = requireTransition(tx.Exec(`UPDATE operations SET error_code='reconciled_unknown',reserve_bytes=0
 WHERE channel=? AND id=? AND fingerprint=? AND `+dvcUnknown, r.name, k.Operation, k.FP)); err != nil {
			return err
		}
	}
	// Ready following a specific ACK can only release that receipt. A cold
	// reconnect with no pending delivery can confirm the empty queue.
	id := s.ackID
	if s.reviewedKey != nil {
		id = s.reviewedKey.Operation
	}
	if _, err = tx.Exec(`UPDATE operations SET ack_pending=0 WHERE channel=? AND ack_pending=1 AND (?='' OR id=?)
 AND NOT (`+dvcUnknown+`)
 AND EXISTS(SELECT 1 FROM dvc_delivery d WHERE d.binding=? AND d.operation=operations.id AND length(d.digest)=64)`, r.name, id, id, r.binding); err != nil {
		return err
	}
	if id != "" {
		if _, err = tx.Exec(`UPDATE dvc_review SET closed_at=unixepoch() WHERE operation=? AND binding=? AND closed_at IS NULL
 AND EXISTS(SELECT 1 FROM operations WHERE id=? AND channel=? AND state IN ('succeeded','failed','rejected','result_expired'))`, id, r.binding, id, r.name); err != nil {
			return err
		}
	}
	var unresolved bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM operations WHERE channel=? AND (`+dvcUnknown+`))
 OR EXISTS(SELECT 1 FROM operations WHERE channel=? AND `+activeStates+`)
 OR EXISTS(SELECT 1 FROM dvc_delivery WHERE binding=? AND digest IS NULL)`, r.name, r.name, r.binding).Scan(&unresolved); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if k := s.reviewedKey; k != nil {
		r.recordReconciled(k.Operation)
	}
	s.reviewedKey = nil
	s.ackID = ""
	if unresolved {
		return errDVCUnresolved
	}
	return nil
}
