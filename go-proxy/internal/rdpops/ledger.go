// Package rdpops journals only typed operation state. Never persist payloads,
// filenames, raw errors or command lines. The two endpoints keep separate DBs.
package rdpops

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
	_ "modernc.org/sqlite"
)

type State string

const (
	Starting  State = "starting"
	Running   State = "running"
	Waiting   State = "waiting_user"
	Unknown   State = "unknown"
	Succeeded State = "succeeded"
	Failed    State = "failed"
	Rejected  State = "rejected"
	Reviewed  State = "reviewed"
)

var (
	ErrConflict = errors.New("request_conflict")
	ErrBusy     = errors.New("target_busy")
	ErrInvalid  = errors.New("invalid_request")
	ErrFull     = errors.New("journal_full")
	ErrNotFound = errors.New("not_found")
	ErrJournal  = errors.New("journal_unavailable")
)

const retention = 7 * 24 * time.Hour

type Operation struct {
	ID      string `json:"request_id"`
	Kind    string `json:"method"`
	State   State  `json:"state"`
	Updated int64  `json:"updated_ms"`
	// Local to the proxy. The operation envelope on the wire stays unchanged.
	fileSize int64
	digest   string
}

// FileReceipt distinguishes an empty file from an older operation for which
// only the outcome survived. Never expose unvalidated data from the journal.
func (o Operation) FileReceipt() (int64, string, bool) {
	if o.State != Succeeded || (o.Kind != "upload" && o.Kind != "download") || o.fileSize < 0 || !validHash(o.digest) {
		return 0, "", false
	}
	return o.fileSize, o.digest, true
}

func (o Operation) Final() bool {
	return o.State == Succeeded || o.State == Rejected || o.State == Failed || o.State == Reviewed
}

type Ledger struct {
	mu    sync.Mutex
	lock  windows.Handle
	db    *sql.DB
	quota int
	now   func() time.Time
}

func Open(root string) (*Ledger, error) {
	// Crash recovery must never declare another live process's work lost.
	// Leave the empty lock file in the protected profile. Windows drops the
	// exclusive share reservation even after an abnormal termination.
	name, err := windows.UTF16PtrFromString(filepath.Join(root, "operations.lock"))
	if err != nil {
		return nil, ErrJournal
	}
	lock, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_ALWAYS, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, ErrJournal
	}
	owned := false
	defer func() {
		if !owned {
			windows.CloseHandle(lock)
		}
	}()
	db, e := sql.Open("sqlite", filepath.Join(root, "operations.db"))
	if e != nil {
		return nil, ErrJournal
	}
	db.SetMaxOpenConns(1)
	if _, e = db.Exec(`PRAGMA busy_timeout=1000;
 PRAGMA synchronous=FULL;
 CREATE TABLE IF NOT EXISTS operations(
  owner TEXT NOT NULL,id TEXT NOT NULL,kind TEXT NOT NULL,target TEXT NOT NULL,
  fingerprint TEXT NOT NULL,state TEXT NOT NULL,updated INTEGER NOT NULL,
  PRIMARY KEY(owner,id));
 CREATE UNIQUE INDEX IF NOT EXISTS held ON operations(target)
 WHERE state IN ('starting','running','waiting_user','unknown');
 CREATE TABLE IF NOT EXISTS prepared_files(
  owner TEXT NOT NULL,id TEXT NOT NULL,meta TEXT NOT NULL,PRIMARY KEY(owner,id));
 CREATE TRIGGER IF NOT EXISTS expire_prepared AFTER DELETE ON operations
 BEGIN DELETE FROM prepared_files WHERE owner=OLD.owner AND id=OLD.id; END;
 CREATE TABLE IF NOT EXISTS task_receipts(
  owner TEXT NOT NULL,id TEXT NOT NULL,meta TEXT NOT NULL,PRIMARY KEY(owner,id));
 CREATE TRIGGER IF NOT EXISTS expire_task_receipt AFTER DELETE ON operations
 BEGIN DELETE FROM task_receipts WHERE owner=OLD.owner AND id=OLD.id; END;
 CREATE TABLE IF NOT EXISTS report_versions(
  slot TEXT PRIMARY KEY, revision TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS report_receipts(
  owner TEXT NOT NULL,id TEXT NOT NULL,proof TEXT NOT NULL,meta TEXT NOT NULL,
  PRIMARY KEY(owner,id));
 CREATE TRIGGER IF NOT EXISTS expire_report_receipt AFTER DELETE ON operations
 BEGIN DELETE FROM report_receipts WHERE owner=OLD.owner AND id=OLD.id; END;
 CREATE TABLE IF NOT EXISTS file_receipts(
  owner TEXT NOT NULL,id TEXT NOT NULL,size INTEGER NOT NULL CHECK(size>=0),
  sha256 TEXT NOT NULL CHECK(length(sha256)=64),PRIMARY KEY(owner,id));
 CREATE TRIGGER IF NOT EXISTS expire_file_receipt AFTER DELETE ON operations
 BEGIN DELETE FROM file_receipts WHERE owner=OLD.owner AND id=OLD.id; END;
 UPDATE operations SET state='failed' WHERE kind='screenshot' AND state IN ('starting','running','unknown');
 UPDATE operations SET state='unknown' WHERE state IN ('starting','running','waiting_user');`); e != nil {
		db.Close()
		return nil, ErrJournal
	}
	owned = true
	return &Ledger{db: db, lock: lock, quota: 10000, now: time.Now}, nil
}
func (l *Ledger) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.db.Close()
	if l.lock != 0 {
		windows.CloseHandle(l.lock)
		l.lock = 0
	}
}
func Hash(parts ...string) string {
	h := sha256.New()
	for _, s := range parts {
		fmt.Fprintf(h, "%d:", len(s))
		h.Write([]byte(s))
	}
	return hex.EncodeToString(h.Sum(nil))
}
func validHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	_, e := hex.DecodeString(h)
	return e == nil
}
func idTime(id string) (time.Time, bool) {
	v, e := uuid.Parse(id)
	if e != nil || v.String() != id || v.Version() != 7 || v.Variant() != uuid.RFC4122 {
		return time.Time{}, false
	}
	sec, nsec := v.Time().UnixTime()
	return time.Unix(sec, nsec), true
}
func ValidID(id string) bool { _, ok := idTime(id); return ok }
func validKind(s string) bool {
	switch s {
	case "open_test_form", "select_test_item", "fill_test_field", "type_test_digits", "screenshot", "upload", "download", "start_1c", "ensure_toolkit", "run_task", "run_report", "stop_process", "copy_file", "move_file", "archive_files":
		return true
	}
	return false
}

// A separate table keeps the seven-column INSERT used by older builds valid.
// The deletion trigger also runs when such a build prunes expired operations.
const operationFields = "SELECT id,kind,state,updated,COALESCE(size,0),COALESCE(sha256,'')"
const operationSource = " FROM operations LEFT JOIN file_receipts USING(owner,id) WHERE owner=?"

func (l *Ledger) Get(owner, id string) (Operation, error) {
	var o Operation
	err := l.db.QueryRow(operationFields+operationSource+" AND id=?", owner, id).
		Scan(&o.ID, &o.Kind, &o.State, &o.Updated, &o.fileSize, &o.digest)
	if errors.Is(err, sql.ErrNoRows) {
		return Operation{}, ErrNotFound
	}
	if err != nil {
		return Operation{}, ErrJournal
	}
	return o, nil
}

// Reserve persists intent before the executor can run. Unknown outcomes
// retain their target, even under a different key or after a restart.
func (l *Ledger) Reserve(owner, id, kind, target, fp string) (Operation, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var o Operation
	issued, ok := idTime(id)
	now := l.now()
	if !ok || !validKind(kind) || !validHash(owner) || !validHash(target) || !validHash(fp) || issued.After(now.Add(5*time.Minute)) || now.Sub(issued) >= retention {
		return o, false, ErrInvalid
	}
	tx, e := l.db.Begin()
	if e != nil {
		return o, false, ErrJournal
	}
	defer tx.Rollback()
	var oldTarget, oldFP string
	e = tx.QueryRow(operationFields+",target,fingerprint"+operationSource+" AND id=?", owner, id).
		Scan(&o.ID, &o.Kind, &o.State, &o.Updated, &o.fileSize, &o.digest, &oldTarget, &oldFP)
	if e == nil {
		if oldTarget != target || oldFP != fp || o.Kind != kind {
			return Operation{}, false, ErrConflict
		}
		return o, false, nil
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return o, false, ErrJournal
	}
	// Retain completion for longer than the key can be valid, including skew.
	if _, e = tx.Exec("DELETE FROM operations WHERE updated<? AND state IN ('succeeded','failed','rejected','reviewed')", now.Add(-retention-5*time.Minute).UnixMilli()); e != nil {
		return o, false, ErrJournal
	}
	var count, busy int
	if e = tx.QueryRow("SELECT count(*),count(*) FILTER(WHERE target=? AND state IN ('starting','running','waiting_user','unknown')) FROM operations", target).Scan(&count, &busy); e != nil {
		return o, false, ErrJournal
	}
	if busy > 0 {
		return o, false, ErrBusy
	}
	if count >= l.quota {
		return o, false, ErrFull
	}
	o = Operation{ID: id, Kind: kind, State: Starting, Updated: now.UnixMilli()}
	if _, e = tx.Exec("INSERT INTO operations VALUES(?,?,?,?,?,?,?)", owner, id, kind, target, fp, o.State, o.Updated); e != nil || tx.Commit() != nil {
		return Operation{}, false, ErrJournal
	}
	return o, true, nil
}

// CompleteTransfer commits the verified receiver acknowledgement and outcome
// together. A failed commit leaves the target reserved for reconciliation.
func (l *Ledger) CompleteTransfer(owner, id string, size int64, digest string) error {
	if size < 0 || !validHash(digest) {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	tx, err := l.db.Begin()
	if err != nil {
		return ErrJournal
	}
	defer tx.Rollback()
	v, err := tx.Exec(`UPDATE operations SET state='succeeded',updated=?
 WHERE owner=? AND id=? AND kind IN ('upload','download') AND state='running'`, l.now().UnixMilli(), owner, id)
	if err != nil {
		return ErrJournal
	}
	if n, err := v.RowsAffected(); err != nil || n != 1 {
		return ErrConflict
	}
	v, err = tx.Exec("INSERT INTO file_receipts(owner,id,size,sha256) VALUES(?,?,?,?)", owner, id, size, digest)
	if err != nil {
		return ErrJournal
	}
	if n, err := v.RowsAffected(); err != nil || n != 1 || tx.Commit() != nil {
		return ErrJournal
	}
	return nil
}

func (l *Ledger) Update(owner, id string, next State) (Operation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cur, e := l.Get(owner, id)
	if e != nil {
		return Operation{}, e
	}
	if cur.State == next {
		return cur, nil
	}
	if cur.Final() || next == Reviewed && cur.State != Unknown {
		return cur, ErrConflict
	}
	switch next {
	case Running, Waiting, Unknown, Succeeded, Rejected, Failed, Reviewed:
	default:
		return cur, ErrInvalid
	}
	cur.Updated = l.now().UnixMilli()
	v, err := l.db.Exec("UPDATE operations SET state=?,updated=? WHERE owner=? AND id=? AND state=?", next, cur.Updated, owner, id, cur.State)
	if err != nil {
		return cur, ErrJournal
	}
	if n, err := v.RowsAffected(); err != nil || n != 1 {
		return cur, ErrJournal
	}
	cur.State = next
	return cur, nil
}
func (l *Ledger) Pending(owner string) ([]Operation, error) {
	return l.list(owner, " AND state IN ('starting','running','waiting_user','unknown')")
}
func (l *Ledger) Recent(owner string) ([]Operation, error) {
	return l.list(owner, "")
}
func (l *Ledger) list(owner, filter string) ([]Operation, error) {
	rows, err := l.db.Query(operationFields+operationSource+filter+" ORDER BY updated DESC LIMIT 101", owner)
	if err != nil {
		return nil, ErrJournal
	}
	defer rows.Close()
	var out []Operation
	for rows.Next() {
		var o Operation
		if rows.Scan(&o.ID, &o.Kind, &o.State, &o.Updated, &o.fileSize, &o.digest) != nil {
			return nil, ErrJournal
		}
		out = append(out, o)
	}
	if rows.Err() != nil {
		return nil, ErrJournal
	}
	return out, nil
}
