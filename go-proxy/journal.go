package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

type journal struct {
	dvc              bool
	cross            *channelOperations
	db               *sql.DB
	lock             *os.File
	stats            atomic.Pointer[object]
	sample, pressure chan struct{}
	interval         time.Duration
}

func openJournal(path string) (*journal, error) {
	if filepath.Base(path) != "operations.sqlite3" {
		return nil, errors.New("expected copy of operations.sqlite3")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	l, err := lockDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		l.Close()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	j := &journal{db: db, lock: l, interval: defaultCleanupInterval, sample: make(chan struct{}, 1), pressure: make(chan struct{}, 1)}
	// Give a concurrent read-only inspector time to release a short read lock
	// before declaring a durable transition lost. Never wait past a long lock.
	_, err = db.Exec(`PRAGMA busy_timeout=500; PRAGMA synchronous=FULL; PRAGMA journal_mode=DELETE; PRAGMA max_page_count=32768;
    CREATE TABLE IF NOT EXISTS operations (
    id TEXT PRIMARY KEY, channel TEXT NOT NULL, request_key TEXT NOT NULL, fingerprint TEXT NOT NULL,
    tool TEXT NOT NULL, state TEXT NOT NULL, created REAL NOT NULL, updated REAL NOT NULL, expires REAL,
    result TEXT, result_bytes INTEGER NOT NULL DEFAULT 0,error_code TEXT,UNIQUE(channel,request_key));`)
	if err == nil {
		for _, col := range []struct{ name, sqlType string }{
			{"event_seq", "INTEGER NOT NULL DEFAULT 0"}, {"context", "TEXT"}, {"progress", "TEXT"}, {"progress_bytes", "INTEGER NOT NULL DEFAULT 0"},
			{"execution_outcome", "TEXT"}, {"rejection_reason", "TEXT"}, {"reserve_bytes", "INTEGER NOT NULL DEFAULT 0"},
			{"short_allowed", "INTEGER NOT NULL DEFAULT 0"}, {"internal_read", "INTEGER NOT NULL DEFAULT 0"}, {"ack_pending", "INTEGER NOT NULL DEFAULT 0"},
		} {
			var count int
			err = db.QueryRow("SELECT count(*) FROM pragma_table_info('operations') WHERE name=?", col.name).Scan(&count)
			if err != nil {
				break
			}
			if count == 0 {
				_, err = db.Exec("ALTER TABLE operations ADD COLUMN " + col.name + " " + col.sqlType)
				if err != nil {
					break
				}
			}
		}
	}
	if err == nil {
		_, err = db.Exec(dispatchSchema)
		if err == nil {
			err = j.recoverySchema()
		}
	}
	if err == nil {
		_, err = db.Exec(httpDeliverySchema)
	}
	if err == nil {
		_, err = db.Exec(retentionSchema)
	}
	if err == nil {
		err = j.recoverReservations()
	}
	if err != nil {
		j.close()
		return nil, err
	}
	return j, nil
}
func (j *journal) close() { j.db.Close(); j.lock.Close() }

// An old HTTP executor has no durable receipt. A restart ends its delivery
// window, but must never free the request key or erase the uncertain outcome.
func (j *journal) recoverReservations() error {
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var dvc bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='dvc_delivery')").Scan(&dvc); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE operations SET state='unknown',error_code='executor_restarted',updated=unixepoch('subsec') WHERE state IN ('queued','running','awaiting_approval')"); err != nil {
		return err
	}
	if !dvc {
		_, err = tx.Exec(`UPDATE operations SET reserve_bytes=0 WHERE reserve_bytes>0 AND state='unknown'
		 AND NOT EXISTS (SELECT 1 FROM http_delivery WHERE operation=operations.id)
		 AND NOT EXISTS (SELECT 1 FROM file_dispatch WHERE operation_id=operations.id)`)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (j *journal) snapshot(channel, id string) (object, error) {
	return j.snapshotContext(context.Background(), channel, id)
}

// Match the DVC status API without exposing SQLite details or implying that
// a previous dispatch was cancelled. Keep caller cancellation distinct.
func operationStoreFailure(err error) (object, error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	return failure("operation_store_unavailable"), nil
}

func (j *journal) snapshotContext(ctx context.Context, channel, id string) (object, error) {
	// Never require a write to read a known key, even when SQLite is full.
	var expired bool
	var key, state string
	var created, updated float64
	var expires sql.NullFloat64
	var errmsg, result, progress, storedContext, outcome, rejection sql.NullString
	var internal, ackPending bool
	var seq int
	err := j.db.QueryRowContext(ctx, "SELECT request_key,state,created,updated,expires,error_code,result,progress,event_seq,context,"+receiptOutcome+",rejection_reason,internal_read,ack_pending,"+expiredResult+" FROM operations WHERE channel=? AND id=?", channel, id).Scan(&key, &state, &created, &updated, &expires, &errmsg, &result, &progress, &seq, &storedContext, &outcome, &rejection, &internal, &ackPending, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return object{"success": false, "error": "operation_not_found"}, nil
	}
	if err != nil {
		return operationStoreFailure(err)
	}
	if expired || state == "result_expired" {
		state = "result_expired"
		errmsg = sql.NullString{String: state, Valid: true}
		result.Valid, progress.Valid = false, false
	}
	out := object{"success": true, "operation_id": id, "request_id": key, "status": state, "created_at": created, "updated_at": updated, "error": nil, "result": nil, "progress": nil, "result_expires_at": nil, "result_ttl_seconds": 86400}
	if expires.Valid {
		out["result_expires_at"] = expires.Float64
	}
	if errmsg.Valid {
		out["error"] = errmsg.String
	}
	if result.Valid {
		var data object
		dec := json.NewDecoder(strings.NewReader(result.String))
		dec.UseNumber()
		if err := dec.Decode(&data); err != nil {
			return nil, err
		}
		delete(data, "id") // the DVC wire body includes the transport identifier
		out["result"] = data
	}
	if internal {
		delete(out, "request_id")
	}
	receiptFields(out, outcome.String, rejection.String, ackPending)
	if progress.Valid {
		var p object
		if err = json.Unmarshal([]byte(progress.String), &p); err != nil || p == nil {
			return nil, errors.New("invalid stored progress")
		}
		p["scope"] = "intermediate_snapshot"
		p["operation_id"] = id
		p["sequence"] = seq
		out["progress"] = p
	}
	var config object
	if storedContext.Valid {
		if err := json.Unmarshal([]byte(storedContext.String), &config); err != nil {
			return nil, err
		}
	}
	currentDiagnostics(out, config)
	return out, nil
}

// Python json.dumps(ensure_ascii=False) uses short escapes and leaves HTML,
// non-ASCII and U+2028/2029 literal. Only the legacy string fields are hashed.
func pyString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\b':
			b.WriteString("\\b")
		case '\f':
			b.WriteString("\\f")
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case '\t':
			b.WriteString("\\t")
		default:
			if r < 32 {
				fmt.Fprintf(&b, "\\u%04x", r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

type lookupArgs struct {
	RequestID        string `json:"request_id"`
	Code             string `json:"code"`
	ExecutionContext string `json:"execution_context,omitempty"`
	WaitTimeoutMS    int    `json:"wait_timeout_ms,omitempty"`
}

func (j *journal) reserve(l *lane, a lookupArgs, denial string, opContext object) (id string, created bool, err error) {
	return j.reserveContext(context.Background(), l, a, denial, opContext)
}

func (j *journal) reserveContext(ctx context.Context, l *lane, a lookupArgs, denial string, opContext object) (id string, created bool, err error) {
	if j.cross != nil {
		unlock, why := j.cross.guard(ctx, l.name, a.RequestID, j.cross.hub.j)
		defer unlock()
		if why != "" {
			return "", false, errors.New(why)
		}
	}
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	digest := localCodeFingerprint(a.Code, a.ExecutionContext)
	var previous string
	err = tx.QueryRowContext(ctx, "SELECT id,fingerprint FROM operations WHERE channel=? AND request_key=?", l.name, a.RequestID).Scan(&id, &previous)
	if err == nil {
		if previous != digest {
			return "", false, errors.New("request_conflict")
		}
		return id, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	// The lane state is checked outside the SQL transaction by the caller.
	if denial != "" {
		return "", false, errors.New(denial)
	}
	if !l.available.Load() {
		return "", false, errors.New("consumer_unavailable")
	}
	u, err := measure(tx)
	if err != nil {
		return "", false, err
	}
	if reason := u.reason(); reason != "" {
		if reason == "page_reserve" {
			signalMaintenance(j.pressure)
		}
		return "", false, &quotaError{reason}
	}
	id = uuid.NewString()
	info, _ := json.Marshal(opContext)
	_, err = tx.ExecContext(ctx, "INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,context,reserve_bytes) VALUES (?,?,?,?,'execute_code','queued',unixepoch('subsec'),unixepoch('subsec'),?,?)", id, l.name, a.RequestID, digest, string(info), resultLimit)
	if err != nil {
		return "", false, err
	}
	return id, true, tx.Commit()
}

func (j *journal) submit(ctx context.Context, l *lane, a lookupArgs) (object, error) {
	if n := utf8.RuneCountInString(a.RequestID); n < 1 || n > 128 {
		return failure("invalid_request_id"), nil
	}
	// Account for the caller and pin its intended form before looking in
	// either journal. A single bounded overflow lookup may reuse an existing
	// key but cannot become a new command, even if the queue clears meanwhile.
	cmd := &job{trace: traceFrom(ctx), tool: "execute_code", args: object{"code": a.Code, "execution_context": a.ExecutionContext}, journal: j, done: make(chan object, 1)}
	denial := l.admit(cmd)
	until := cmd.deadline
	if denial != "" {
		if !l.retryLookup.CompareAndSwap(false, true) {
			return failure(denial), nil
		}
		defer l.retryLookup.Store(false)
		until = time.Now().Add(admissionWait)
	}
	admission, stop := context.WithDeadline(ctx, until)
	defer stop()
	release := func() {
		l.mutex.Lock()
		l.releaseAdmissionLocked(cmd)
		l.mutex.Unlock()
	}
	if prior := protectedRetry(admission, l.name, a); prior != nil {
		release()
		if admission.Err() != nil {
			return failure(admissionFailure(ctx, denial)), nil
		}
		if prior["success"] == true {
			traceFrom(ctx).event(callEvent{Stage: "reused"})
		}
		return prior, nil
	}
	id, created, err := j.reserveContext(admission, l, a, denial, l.operationContext(a.ExecutionContext))
	if err != nil || !created {
		release()
		if admission.Err() != nil {
			return failure(admissionFailure(ctx, denial)), nil
		}
	}
	if err != nil {
		var sqliteErr interface{ Code() int }
		if errors.As(err, &sqliteErr) && sqliteErr.Code()&255 == 13 { // SQLITE_FULL
			signalMaintenance(j.pressure)
			err = &quotaError{"sqlite_full"}
		}
		var quota *quotaError
		if errors.As(err, &quota) {
			l.refused("", quota.Error())
			return object{"success": false, "error": quota.Error(), "reason": quota.reason}, nil
		}
		switch err.Error() {
		case queueFull, "consumer_changed", "reconciliation_required", "operation_store_unavailable", "file_channel_blocked", "file_channel_read_only", "request_conflict", "consumer_unavailable", "tool_unavailable", "client_context_unavailable":
			l.refused("", err.Error())
			return failure(err.Error()), nil
		}
		// Admission refusals and quota errors above have their own public
		// codes. A failed journal transaction must not fall back to send().
		return operationStoreFailure(err)
	}
	if !created {
		cmd.trace.event(callEvent{Stage: "reused"})
		return j.snapshotContext(admission, l.name, id)
	} else {
		done := make(chan struct{})
		cmd.id = id
		go func() {
			defer close(done)
			// Client cancellation only ends the status wait. The accepted command is owned by the proxy.
			startCtx, cancel := context.WithDeadline(l.ctx, cmd.deadline)
			defer cancel()
			reply, sendErr := l.send(startCtx, cmd)
			if errors.Is(sendErr, context.DeadlineExceeded) || reply["error"] == startExpired {
				j.db.Exec("UPDATE operations SET state='failed',error_code=?,reserve_bytes=0,updated=unixepoch('subsec') WHERE id=? AND state='queued'", startExpired, id)
				return
			}
			if sendErr != nil || reply["error"] == "reconciliation_required" || reply["error"] == "consumer_unavailable" || reply["error"] == "file_channel_read_only" || reply["error"] == "consumer_changed" || reply["error"] == "file_channel_blocked" || reply["error"] == "operation_store_unavailable" {
				j.db.Exec("UPDATE operations SET state='failed',error_code='not_dispatched',reserve_bytes=0,updated=unixepoch('subsec') WHERE id=? AND state='queued'", id)
				j.abandon(id, "delivery_unknown")
			}
		}()
		if a.WaitTimeoutMS > 0 {
			timer := time.NewTimer(time.Duration(a.WaitTimeoutMS) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-done:
			case <-ctx.Done():
			case <-timer.C:
			}
		}
	}
	return j.snapshot(l.name, id)
}

func (j *journal) abandon(id, reason string) error {
	_, err := j.db.Exec("UPDATE operations SET state='unknown',error_code=?,updated=unixepoch('subsec') WHERE id=? AND state IN ('queued','running','awaiting_approval')", reason, id)
	return err
}
func requireTransition(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errors.New("operation transition rejected")
	}
	return nil
}
func (j *journal) running(id string) error {
	return requireTransition(j.db.Exec("UPDATE operations SET state='running',updated=unixepoch('subsec') WHERE id=? AND state='queued'", id))
}
func (j *journal) finish(id string, out object) error {
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	summary, err := finishOperation(tx, id, out)
	if err != nil {
		return err
	}
	return commitReceipt(tx, out, summary)
}
