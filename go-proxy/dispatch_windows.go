package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// Only transport metadata belongs here. In particular, no command parameters,
// client keys or response bodies. An unclean receipt is never evicted by age.
const dispatchSchema = `
CREATE TABLE IF NOT EXISTS retired_session(channel TEXT,session TEXT,PRIMARY KEY(channel,session));
CREATE TABLE IF NOT EXISTS file_channel (
 channel TEXT PRIMARY KEY, session TEXT NOT NULL, generation INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS file_dispatch (
 channel TEXT NOT NULL, session TEXT NOT NULL, id TEXT NOT NULL,
 role TEXT NOT NULL CHECK(role IN ('active','control')),
 tool TEXT NOT NULL, risk TEXT NOT NULL, operation_id TEXT,
 fingerprint TEXT NOT NULL, expires_at TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('intent','published','finished','unknown','cancelled')),
 created INTEGER NOT NULL, updated INTEGER NOT NULL, cleaned INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(channel,id)
);
CREATE UNIQUE INDEX IF NOT EXISTS file_slot ON file_dispatch(channel,role)
 WHERE state IN ('intent','published');
CREATE INDEX IF NOT EXISTS file_history ON file_dispatch(channel,cleaned,updated);
`

func (j *journal) checkOutstanding(channel string) error {
	var pending bool
	if err := j.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM file_dispatch
        WHERE channel=? AND state IN ('intent','published'))`, channel).Scan(&pending); err != nil {
		return err
	}
	// Neither a missing request nor a free executor.lock proves non-execution.
	// Keep the original session intact until reconciliation.
	if pending {
		return errors.New("file_dispatch_unresolved")
	}
	return nil
}

func (j *journal) bindSession(channel, session string) error {
	_, err := j.db.Exec(`INSERT INTO file_channel(channel,session,generation) VALUES(?,?,1)
        ON CONFLICT(channel) DO UPDATE SET session=excluded.session,generation=generation+1`, channel, session)
	return err
}

func (l *lane) recordIntent(cmd *job, data []byte, expires string) error {
	tx, err := l.files.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	role, risk := "active", "unclassified"
	if cmd == l.control {
		role = "control"
	}
	switch cmd.tool {
	case "execute_query", "analyze_query":
		risk = "query"
	case "execute_code":
		risk = "code"
	case "restart_1c_session", "close_1c_session":
		risk = "session"
	}
	key := ""
	if l.localRecovery {
		key = readIdentity(cmd.tool, cmd.args)
	}
	if key != "" {
		risk = "constant_read"
	}
	var operation any
	if cmd.journal != nil {
		if cmd.journal != l.files {
			return errors.New("operation_store_mismatch")
		}
		operation = cmd.id
		if err := requireTransition(tx.Exec(`UPDATE operations SET state='running',updated=unixepoch('subsec')
            WHERE channel=? AND id=? AND state='queued'`, l.name, cmd.id)); err != nil {
			return err
		}
	}
	if err := requireTransition(tx.Exec(`INSERT INTO file_dispatch
        (channel,session,id,role,tool,risk,operation_id,fingerprint,expires_at,state,created,updated,read_key)
        SELECT channel,session,?,?,?,?,?,?,?,'intent',unixepoch(),unixepoch(),?
        FROM file_channel WHERE channel=? AND session=?`,
		cmd.id, role, cmd.tool, risk, operation, fmt.Sprintf("%x", sha256.Sum256(data)), expires, key, l.name, filepath.Base(l.directory))); err != nil {
		return err
	}
	return tx.Commit()
}

// The rename is the only executable publication. Never recreate a request after
// a failed commit: 1C may already have moved it to .running.
func (l *lane) dispatch(ctx context.Context, cmd *job, move func(context.Context, string, string) error) error {
	if cmd.deadline.IsZero() {
		cmd.deadline = time.Now().Add(180 * time.Second)
	}
	if err := checkSession(l.directory, l.name); err != nil {
		return err
	}
	if sid, err := pointer(filepath.Dir(l.directory), l.name); err != nil || sid != filepath.Base(l.directory) {
		return invalid
	}
	// A clean session resumed from TASK-025 may still have the old marker.
	// Advertise before publication, never change the mode of a claimed job.
	if err := advertiseAck(l.directory, l.name); err != nil {
		return err
	}
	expires := cmd.deadline.UTC().Format("20060102150405")
	body := cmd.wire()
	body["channel"], body["expires_at"] = l.name, expires
	temp, data, err := stageJSON(l.directory, body)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = l.recordIntent(cmd, data, expires); err != nil {
		return err
	}
	cmd.trace.event(callEvent{Session: filepath.Base(l.directory), Stage: "intent"})
	path := filepath.Join(l.directory, cmd.id+".request.json")
	l.mutex.Lock()
	eligible := cmd.epoch == l.epoch && !l.retired && !l.parked && l.targetPresentLocked(cmd, time.Now())
	l.mutex.Unlock()
	if !eligible {
		err = context.Canceled
	} else {
		err = move(ctx, temp, path)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// These errors are possible only before the executable rename.
			tx, e := l.files.db.Begin()
			if e != nil {
				return e
			}
			defer tx.Rollback()
			if e = requireTransition(tx.Exec(`UPDATE file_dispatch SET state='cancelled',cleaned=1,updated=unixepoch()
				WHERE channel=? AND session=? AND id=? AND state='intent'`, l.name, filepath.Base(l.directory), cmd.id)); e != nil {
				return e
			}
			if cmd.journal != nil {
				why := "not_dispatched"
				if errors.Is(err, context.DeadlineExceeded) {
					why = startExpired
				}
				if e = requireTransition(tx.Exec("UPDATE operations SET state='failed',error_code=?,reserve_bytes=0,updated=unixepoch('subsec') WHERE id=? AND state='running'", why, cmd.id)); e != nil {
					return e
				}
			}
			if e = tx.Commit(); e != nil {
				return e
			}
		}
		return err
	}
	cmd.trace.event(callEvent{Stage: "dispatched"})
	return requireTransition(l.files.db.Exec(`UPDATE file_dispatch SET state='published',updated=unixepoch()
        WHERE channel=? AND session=? AND id=? AND state='intent'`, l.name, filepath.Base(l.directory), cmd.id))
}

func moveRequest(ctx context.Context, temp, dest string) error {
	src, err := windows.UTF16PtrFromString(temp)
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(dest)
	if err != nil {
		return err
	}
	return retrySharing(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return windows.MoveFile(src, dst)
	})
}

func (j *journal) cleaned(channel, session, id string) error {
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE file_dispatch SET cleaned=1 WHERE channel=? AND session=? AND id=? AND (state='finished' OR reason='withdrawn')`, channel, session, id); err != nil {
		return err
	}
	// Age-based pruning belongs to the daily worker. Keep the existing
	// per-channel history ceiling even between runs.
	if _, err = tx.Exec(`DELETE FROM file_dispatch WHERE rowid IN
 (SELECT rowid FROM file_dispatch WHERE channel=? AND `+removable+`
 ORDER BY updated DESC,rowid DESC LIMIT ? OFFSET 10000)`, channel, batchRows); err != nil {
		return err
	}
	return tx.Commit()
}
