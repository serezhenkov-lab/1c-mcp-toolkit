package main

import (
	"errors"
	"strings"
)

// Persist only a digest of the negotiated result lease. A legacy HTTP client
// has no proof of delivery and cannot complete an operation after a restart.
const httpDeliverySchema = `CREATE TABLE IF NOT EXISTS http_delivery(
 channel TEXT PRIMARY KEY COLLATE NOCASE, operation TEXT NOT NULL UNIQUE, receipt TEXT NOT NULL)`

func (j *journal) dispatchHTTP(name, id, receipt string) error {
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
	return tx.Commit()
}

func (r *channelRegistry) recoverHTTP() error {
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
	}
	return rows.Err()
}

func (j *journal) finishHTTP(name, id, receipt string, out object, late bool) error {
	if receipt == "" {
		return errors.New("missing receipt")
	}
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = requireTransition(tx.Exec("DELETE FROM http_delivery WHERE channel=? COLLATE BINARY AND operation=? AND receipt=?", name, id, digest([]byte(receipt)))); err != nil {
		return err
	}
	if late {
		if err = requireTransition(tx.Exec("UPDATE operations SET state='running' WHERE channel=? AND id=? AND state='unknown' AND error_code IN ('executor_restarted','delivery_unknown')", name, id)); err != nil {
			return err
		}
	}
	if err = finishOperation(tx, id, out); err != nil {
		return err
	}
	return tx.Commit()
}
