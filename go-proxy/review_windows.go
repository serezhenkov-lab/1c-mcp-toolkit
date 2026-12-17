package main

import (
	"errors"
	"log"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

type reviewRequest struct {
	Channel        string `json:"channel"`
	Session        string `json:"session"`
	ID             string `json:"command_id"`
	Generation     int64  `json:"generation"`
	Revision       int64  `json:"decision_version"`
	Check          int64  `json:"check_number"`
	SessionStopped bool   `json:"session_stopped"`
	JobsStopped    bool   `json:"jobs_stopped"`
	DataChecked    bool   `json:"data_checked"`
}

// Only an isolated, unconfirmed delivery can be reviewed. In particular,
// this cannot override a conflicting receipt, a missing fence or live work.
func (l *lane) review(q reviewRequest, actor, owner string) (reason string) {
	if actor == "" || actor != owner || !l.localRecovery || !l.fileChannel {
		return "unauthorized"
	}
	if q.Channel != l.name || !canonical(q.Session) || !canonical(q.ID) || q.Check <= 0 || q.Generation <= 0 || q.Revision <= 0 || !q.SessionStopped || !q.JobsStopped || !q.DataChecked {
		return "invalid_evidence"
	}
	defer func() {
		log.Printf("file_decision channel=%s event=review command_id=%s actor=%s check=%d decision=%s", l.name, q.ID, actor, q.Check, reason)
	}()
	if !l.owner.TryLock() {
		return "channel_busy"
	}
	defer l.owner.Unlock()
	l.mutex.Lock()
	busy := l.active != nil || l.control != nil || len(l.diag.waiters) > 0
	l.mutex.Unlock()
	if busy || l.files == nil {
		return "channel_busy"
	}
	dir := filepath.Dir(l.directory)
	current := filepath.Base(l.directory)
	if q.Session == current {
		return "not_isolated"
	}
	records, err := l.outstanding()
	if err != nil {
		return "store_unavailable"
	}
	var found bool
	for _, d := range records {
		if d.pending() {
			return "channel_busy"
		}
		if d.id == q.ID && d.sid == q.Session && d.state == "unknown" && d.reason == "delivery_unknown" && d.receipt == "" && !d.reviewed {
			found = true
		}
	}
	if !found {
		return "not_reviewable"
	}
	handle, err := exclusive(dir)
	if err != nil {
		return "executor_unavailable"
	}
	defer windows.CloseHandle(handle)
	if sid, e := pointer(dir, l.name); e != nil || sid != current || checkSession(l.directory, l.name) != nil {
		return "invalid_session"
	}
	// No input path is supplied by the operator. Re-read both generations and
	// give late receipts priority. On change the conditional update below fails.
	if _, err = l.inspect(l.directory, records, false); err != nil {
		return "current_evidence_changed"
	}
	old := filepath.Join(dir, q.Session)
	if _, err = l.inspect(old, records, false); err != nil {
		return "old_evidence_changed"
	}
	prefix := filepath.Join(old, q.ID)
	for _, ext := range []string{".response.json", ".response.json.tmp", ".request.json", ".withdrawn", ".ack.json", ".ack.received"} {
		if _, e := os.Lstat(prefix + ext); !errors.Is(e, os.ErrNotExist) {
			return "evidence_changed"
		}
	}
	tx, err := l.files.db.Begin()
	if err != nil {
		return "store_unavailable"
	}
	defer tx.Rollback()
	if err = requireTransition(tx.Exec(`UPDATE file_channel SET revision=revision+1
 WHERE channel=? AND session=? AND generation=? AND revision=? AND target=''
 AND EXISTS(SELECT 1 FROM file_dispatch WHERE channel=? AND session=? AND id=?
 AND state='unknown' AND reason='delivery_unknown' AND receipt='' AND cleaned=0)`,
		l.name, current, q.Generation, q.Revision, l.name, q.Session, q.ID)); err != nil {
		return "stale_decision"
	}
	if _, err = tx.Exec("INSERT INTO file_review VALUES(?,?,?,?,?,?,?,unixepoch())", l.name, q.Session, q.ID, q.Generation, q.Revision, actor, q.Check); err != nil {
		return "store_unavailable"
	}
	if _, err = tx.Exec("INSERT INTO file_decision(stamp,channel,session,id,event) VALUES(unixepoch(),?,?,?,'reviewed')", q.Channel, q.Session, q.ID); err != nil {
		return "store_unavailable"
	}
	if err = tx.Commit(); err != nil {
		return "store_unavailable"
	}
	// Never open the gate directly. Reapply all remaining restrictions under
	// the same owner, preserving unknown and the original reservation.
	l.updateDiagnostics(l.files, l.cycle(filepath.Dir(dir), l.files))
	return "reviewed"
}
