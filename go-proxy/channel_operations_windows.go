package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"hash/crc32"
	"sync"
)

// Both writers take the same short lock before looking in either journal.
// No SQL transaction spans databases, and the lock never covers delivery.
type channelOperations struct {
	hub   *dvcHub
	locks [64]sync.Mutex
}

func (o *channelOperations) guard(name, key string, peer *journal) (func(), string) {
	lock := &o.locks[crc32.ChecksumIEEE([]byte(name+"\x00"+key))%uint32(len(o.locks))]
	lock.Lock()
	var exists bool
	err := peer.db.QueryRow("SELECT EXISTS(SELECT 1 FROM operations WHERE channel=? AND request_key=?)", name, key).Scan(&exists)
	if err != nil {
		return lock.Unlock, "operation_store_unavailable"
	}
	if exists {
		return lock.Unlock, "request_conflict"
	}
	return lock.Unlock, ""
}

// The two existing wire formats hash escaped strings differently. Compare
// against the format of the original journal without rewriting stored hashes.
func localCodeFingerprint(code, execution string) string {
	return digest([]byte("{\"params\":{\"code\":" + pyString(code) + ",\"execution_context\":" + pyString(execution) + "},\"tool\":\"execute_code\"}"))
}

type protectedReader struct{}

func protectedRetry(ctx context.Context, name string, a lookupArgs) object {
	r, _ := ctx.Value(protectedReader{}).(*dvcRoute)
	if r == nil || r.name != name {
		return nil
	}
	var id, fp string
	err := r.h.j.db.QueryRow("SELECT id,fingerprint FROM operations JOIN dvc_delivery ON operation=id WHERE channel=? AND binding=? AND request_key=?", name, r.binding, a.RequestID).Scan(&id, &fp)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return failure("operation_store_unavailable")
	}
	raw, _ := json.Marshal(object{"tool": "execute_code", "params": object{"code": a.Code, "execution_context": a.ExecutionContext}})
	if digest(raw) != fp {
		return failure("request_conflict")
	}
	return r.snapshot(id)
}

// Older journal rows may predate registration. Name alone cannot grant access.
func (r *dvcRoute) linkedLocalJournal() *journal {
	if !r.matchesEndpoint() {
		return nil
	}
	j := r.h.registry.j
	var found int
	if err := j.db.QueryRow("SELECT 1 FROM channel_binding WHERE name=? COLLATE BINARY AND database_id=?", r.name, r.db).Scan(&found); err != nil {
		return nil
	}
	return j
}

func (r *dvcRoute) localRetry(key string, args object, lookup bool) object {
	j := r.linkedLocalJournal()
	if j == nil {
		return nil
	}
	var id, fp string
	err := j.db.QueryRow("SELECT id,fingerprint FROM operations WHERE channel=? AND request_key=?", r.name, key).Scan(&id, &fp)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return failure("operation_store_unavailable")
	}
	if !lookup {
		code, _ := args["code"].(string)
		execution, _ := args["execution_context"].(string)
		if fp != localCodeFingerprint(code, execution) {
			return failure("request_conflict")
		}
	}
	out, err := j.snapshot(r.name, id)
	if err != nil {
		return failure("operation_store_unavailable")
	}
	return out
}
