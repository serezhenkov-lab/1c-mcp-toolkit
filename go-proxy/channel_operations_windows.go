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
	locks [64]struct {
		once sync.Once
		held chan struct{}
	}
}

func (o *channelOperations) guard(ctx context.Context, name, key string, peer *journal) (func(), string) {
	lock := &o.locks[crc32.ChecksumIEEE([]byte(name+"\x00"+key))%uint32(len(o.locks))]
	lock.once.Do(func() { lock.held = make(chan struct{}, 1) })
	select {
	case lock.held <- struct{}{}:
	case <-ctx.Done():
		return func() {}, "operation_store_unavailable"
	}
	unlock := func() { <-lock.held }
	var exists bool
	err := peer.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM operations WHERE channel=? AND request_key=?)", name, key).Scan(&exists)
	if err != nil {
		return unlock, "operation_store_unavailable"
	}
	if exists {
		return unlock, "request_conflict"
	}
	return unlock, ""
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
	err := r.h.j.db.QueryRowContext(ctx, "SELECT id,fingerprint FROM operations JOIN dvc_delivery ON operation=id WHERE channel=? AND binding=? AND request_key=?", name, r.binding, a.RequestID).Scan(&id, &fp)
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
	return r.snapshotContext(ctx, id)
}

// Older journal rows may predate registration. Name alone cannot grant access.
func (r *dvcRoute) linkedLocalJournal() *journal {
	return r.linkedLocalJournalContext(context.Background())
}

func (r *dvcRoute) linkedLocalJournalContext(ctx context.Context) *journal {
	j, _ := r.lookupLocalJournal(ctx)
	return j
}

// Check both sides of the link in one snapshot. A missing link excludes the
// other journal, but a failed check cannot rule out an ambiguous request key.
func (r *dvcRoute) lookupLocalJournal(ctx context.Context) (*journal, error) {
	if r.h.registry == nil {
		return nil, nil
	}
	j := r.h.registry.j
	var found int
	err := j.db.QueryRowContext(ctx, `SELECT 1 FROM channel_endpoint e JOIN channel_binding b
		ON b.name=e.name COLLATE BINARY AND b.database_id=e.database_id
		WHERE e.name=? COLLATE BINARY AND e.database_id=? AND e.profile=? AND e.binding=? AND e.principal=?`,
		r.name, r.db, r.h.proxy, r.binding, r.principal).Scan(&found)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return j, nil
}

func (r *dvcRoute) localRetry(ctx context.Context, key string, args object, lookup bool) object {
	j := r.linkedLocalJournalContext(ctx)
	if j == nil {
		return nil
	}
	var id, fp string
	err := j.db.QueryRowContext(ctx, "SELECT id,fingerprint FROM operations WHERE channel=? AND request_key=?", r.name, key).Scan(&id, &fp)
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
	out, err := j.snapshotContext(ctx, r.name, id)
	if err != nil {
		return failure("operation_store_unavailable")
	}
	return out
}
