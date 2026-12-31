package main

import (
	"context"
	"database/sql"
	"strings"
)

// Both parts are fixed SHA-256 hex values. A client request_id is limited to
// 128 characters on every transport and cannot enter this namespace.
func privateReadKey(k dvcKey) string {
	return "read:" + k.FP + ":" + digest([]byte(k.Operation))
}

func readQuota(tx *sql.Tx, channel string, reserve int64) string {
	var count, used int64
	if err := tx.QueryRow(`SELECT count(*),coalesce(sum(reserve_bytes+
 CASE WHEN `+livePayload+` THEN result_bytes+progress_bytes ELSE 0 END),0)
 FROM operations WHERE channel=? AND internal_read=1`, channel).Scan(&count, &used); err != nil {
		return "operation_store_unavailable"
	}
	if count >= readLimitPerChannel || used+reserve > readBytesPerChannel {
		return "channel_read_limit"
	}
	return ""
}

func dvcRefusal(why string) object {
	switch why {
	case "active_limit", "key_limit", "payload_limit", "page_reserve", "completion_reserve", "channel_read_limit", "sqlite_full":
		return object{"success": false, "error": "operation_quota_exceeded", "reason": why}
	}
	return failure(why)
}

// Before exposing a generated UUID, make it a permanent, cross-journal key.
// An old UUID or an ambiguous command is never classified retroactively.
func (r *dvcRoute) protectRead(c *dvcCall) bool {
	if reg := r.h.registry; reg != nil && reg.j.cross != nil {
		unlock, why := reg.j.cross.guard(context.Background(), r.name, c.request, reg.j)
		defer unlock()
		if why != "" {
			return false
		}
	}
	k := c.key
	return requireTransition(r.h.j.db.Exec(`UPDATE operations SET request_key=?,internal_read=0
 WHERE id=? AND channel=? AND request_key=? AND fingerprint=? AND internal_read=1
 AND EXISTS(SELECT 1 FROM dvc_delivery d WHERE d.operation=operations.id AND d.binding=? AND d.delivery=? AND d.origin=?)`,
		c.request, k.Operation, r.name, privateReadKey(k), k.FP, r.binding, k.Delivery, k.Origin)) == nil
}

// Only confirmed Ready after ACK, or proof that no byte was sent (empty
// marker), permits deletion of expired private reads. Remove both or neither.
func (j *journal) sweepDVCReads() (int, error) {
	tx, e := j.db.Begin()
	if e != nil {
		return 0, e
	}
	defer tx.Rollback()
	args := []any{"execute_query", "get_metadata"}
	for _, name := range dvcExtendedReads {
		args = append(args, name)
	}
	allowed := strings.Repeat("?,", len(args)-1) + "?"
	rows, e := tx.Query(`SELECT o.id FROM operations o JOIN dvc_delivery d ON d.operation=o.id
 WHERE o.internal_read=1 AND o.ack_pending=0 AND o.tool IN (`+allowed+`)
 AND o.state='result_expired' AND o.expires<=unixepoch('subsec') AND (length(d.digest)=64 OR d.digest='')
 AND NOT EXISTS(SELECT 1 FROM dvc_review v WHERE v.operation=o.id) LIMIT ?`, append(args, batchRows)...)
	if e != nil {
		return 0, e
	}
	var ids []string
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return 0, e
		}
		ids = append(ids, id)
	}
	if e = rows.Err(); e != nil {
		return 0, e
	}
	for _, id := range ids {
		if e = requireTransition(tx.Exec("DELETE FROM dvc_delivery WHERE operation=? AND (length(digest)=64 OR digest='')", id)); e != nil {
			return 0, e
		}
		if e = requireTransition(tx.Exec("DELETE FROM operations WHERE id=? AND internal_read=1 AND ack_pending=0 AND state='result_expired'", id)); e != nil {
			return 0, e
		}
	}
	return len(ids), tx.Commit()
}
