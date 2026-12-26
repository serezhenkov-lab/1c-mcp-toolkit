package main

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
)

// Persist only a digest of the negotiated result lease. A legacy HTTP client
// has no proof of delivery and cannot complete an operation after a restart.
const httpDeliverySchema = `CREATE TABLE IF NOT EXISTS http_delivery(
 channel TEXT PRIMARY KEY COLLATE NOCASE, operation TEXT NOT NULL UNIQUE, receipt TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS http_result_ack(
 operation TEXT PRIMARY KEY, channel TEXT NOT NULL, proof TEXT NOT NULL, body_digest BLOB, expires REAL);
CREATE INDEX IF NOT EXISTS http_ack_expiry ON http_result_ack(expires) WHERE expires IS NOT NULL;
CREATE TRIGGER IF NOT EXISTS http_cancel_unsent AFTER DELETE ON http_delivery
 BEGIN DELETE FROM http_result_ack WHERE operation=OLD.operation AND body_digest IS NULL; END`

// Registered HTTP is the only transport that can negotiate this receipt.
// The proof binds the lease to the original database, including a declared move.
// A fresh process has no live form yet, so use the durable binding on retry.
type httpQuery interface {
	QueryRow(string, ...any) *sql.Row
}

func httpReceiptProof(db httpQuery, name, lease string) (string, error) {
	var database, generation string
	err := db.QueryRow(`SELECT b.database_id,coalesce(h.generation,0)
 FROM channel_binding b LEFT JOIN database_home h ON h.database_id=b.database_id
 WHERE b.name=? COLLATE BINARY AND b.file=0`, name).Scan(&database, &generation)
	if err != nil {
		return "", err
	}
	return digest([]byte(database + ":" + generation + ":" + lease)), nil
}

func (j *journal) dispatchHTTP(name, id, receipt string) error {
	return j.dispatchHTTPResult(name, id, receipt, false)
}

func (j *journal) dispatchHTTPResult(name, id, receipt string, replay bool) error {
	if receipt == "" {
		return j.running(id)
	}
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = requireTransition(tx.Exec("UPDATE operations SET state='running',updated=unixepoch('subsec') WHERE channel=? AND id=? AND state='queued'", name, id)); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO http_delivery(channel,operation,receipt) VALUES(?,?,?)", name, id, digest([]byte(receipt))); err != nil {
		return err
	}
	if replay {
		proof, err := httpReceiptProof(tx, name, receipt)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`DELETE FROM http_result_ack WHERE rowid IN
 (SELECT rowid FROM http_result_ack WHERE expires<=unixepoch('subsec') ORDER BY expires LIMIT 16)`); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO http_result_ack(operation,channel,proof) VALUES(?,?,?)", id, name, proof); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *channelRegistry) recoverHTTP() error {
	// Even rebinding the same name to the same database creates a new context.
	// Invalidate a pending proof instead of downgrading it to legacy delivery.
	if _, err := r.j.db.Exec(`CREATE TRIGGER IF NOT EXISTS http_ack_unbind AFTER DELETE ON channel_binding
 BEGIN UPDATE http_result_ack SET proof='' WHERE channel=OLD.name; END;
CREATE TRIGGER IF NOT EXISTS http_ack_rebind AFTER UPDATE ON channel_binding
 BEGIN UPDATE http_result_ack SET proof='' WHERE channel=OLD.name; END`); err != nil {
		return err
	}
	rows, err := r.j.db.Query("SELECT channel,operation FROM http_delivery")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, id string
		if err = rows.Scan(&name, &id); err != nil {
			return err
		}
		b, ok := r.bindings[strings.ToLower(name)]
		if !ok || b.name != name || b.database == "" || b.file && b.dynamic || !canonical(id) {
			r.deactivate(name)
			continue
		}
		l := r.lanes[name]
		if l == nil || l.fileChannel {
			l = newLane(name)
			l.ctx, l.monitor, l.configuredHTTP = r.ctx, r.monitor, !b.dynamic
			r.lanes[name] = l
		}
		b.file = false
		r.bindings[strings.ToLower(name)] = b
		l.registration.channelBinding = b
		l.pendingHTTP = id
		l.httpJournal = r.j
		// Recovery may receive the result before the next poll. Restore only
		// the existing channel's visibility, never a connection or freshness.
		if r.monitor != nil && r.cfg.Monitor.Channels == nil && !r.disabled(name) {
			r.monitor.includeChannel(name, false)
		}
	}
	return rows.Err()
}

func (j *journal) finishHTTP(name, id, receipt string, out object, late bool) error {
	return j.finishHTTPResult(name, id, receipt, out, late, nil)
}

func (j *journal) finishHTTPResult(name, id, receipt string, out object, late bool, rawDigest []byte) error {
	if receipt == "" {
		return errors.New("missing receipt")
	}
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var proof string
	err = tx.QueryRow("SELECT proof FROM http_result_ack WHERE operation=?", id).Scan(&proof)
	if err == nil {
		current, e := httpReceiptProof(tx, name, receipt)
		if e != nil || proof != current || len(rawDigest) != sha256.Size {
			return errors.New("invalid HTTP result receipt")
		}
		if err = requireTransition(tx.Exec(`UPDATE http_result_ack SET body_digest=?,expires=unixepoch('subsec')+86400
 WHERE operation=? AND channel=? AND body_digest IS NULL`, rawDigest, id, name)); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err = requireTransition(tx.Exec("DELETE FROM http_delivery WHERE channel=? COLLATE BINARY AND operation=? AND receipt=?", name, id, digest([]byte(receipt)))); err != nil {
		return err
	}
	if late {
		if err = requireTransition(tx.Exec("UPDATE operations SET state='running' WHERE channel=? AND id=? AND state='unknown' AND error_code IN ('executor_restarted','delivery_unknown')", name, id)); err != nil {
			return err
		}
	}
	summary, err := finishOperation(tx, id, out)
	if err != nil {
		return err
	}
	return commitReceipt(tx, out, summary)
}

// Lost ACK after COMMIT. Never touch the operation, its contents or its TTL.
func (j *journal) acknowledgeHTTP(name, id, lease string, rawDigest []byte) bool {
	if j == nil || !canonical(id) || !canonical(lease) || len(rawDigest) != sha256.Size {
		return false
	}
	proof, err := httpReceiptProof(j.db, name, lease)
	if err != nil {
		return false
	}
	var found bool
	err = j.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM http_result_ack a
 JOIN operations o ON o.id=a.operation AND o.channel=a.channel
 WHERE a.operation=? AND a.channel=? AND a.proof=? AND a.body_digest=?
 AND a.expires>unixepoch('subsec') AND o.state!='result_expired'
 AND (o.expires IS NULL OR o.expires>unixepoch('subsec')))`, id, name, proof, rawDigest).Scan(&found)
	return err == nil && found
}
