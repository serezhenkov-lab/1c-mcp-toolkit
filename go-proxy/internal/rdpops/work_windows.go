package rdpops

import (
	"encoding/json"
	"toolkit-proxy/internal/rdpfiles"
)

// Persist no names or paths. Commit the receipt with the outcome. Lost
// storage must never cause the original command to be issued a second time.
func (l *Ledger) CompleteWork(owner string, op Operation, v rdpfiles.Prepared) (Operation, error) {
	if !v.Valid(op.Kind) {
		return Operation{}, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	tx, e := l.db.Begin()
	if e != nil {
		return Operation{}, ErrJournal
	}
	defer tx.Rollback()
	b, _ := json.Marshal(v)
	state := Succeeded
	if v.Reason != "" {
		state = Failed
	}
	now := l.now().UnixMilli()
	r, e := tx.Exec("UPDATE operations SET state=?,updated=? WHERE owner=? AND id=? AND kind=? AND state IN ('starting','unknown','running')", state, now, owner, op.ID, op.Kind)
	if e != nil {
		return Operation{}, ErrJournal
	}
	if n, e := r.RowsAffected(); e != nil || n != 1 {
		return Operation{}, ErrConflict
	}
	if _, e = tx.Exec("INSERT INTO prepared_files VALUES(?,?,?)", owner, op.ID, string(b)); e != nil || tx.Commit() != nil {
		return Operation{}, ErrJournal
	}
	op.State, op.Updated = state, now
	return op, nil
}
func (l *Ledger) Prepared(owner string, op Operation) (rdpfiles.Prepared, bool) {
	var b []byte
	var v rdpfiles.Prepared
	if !op.Final() || !rdpfiles.WorkMethod(op.Kind) || l.db.QueryRow("SELECT meta FROM prepared_files WHERE owner=? AND id=?", owner, op.ID).Scan(&b) != nil || json.Unmarshal(b, &v) != nil || !v.Valid(op.Kind) || (op.State == Succeeded) != (v.Reason == "") {
		return rdpfiles.Prepared{}, false
	}
	return v, true
}
