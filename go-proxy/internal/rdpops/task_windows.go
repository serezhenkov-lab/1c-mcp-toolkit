package rdpops

import (
	"encoding/json"

	"toolkit-proxy/internal/rdptasks"
)

// Only final built-in reports have a durable receipt. Never store a PID,
// a command, a path or unbounded diagnostics from a peer.
func validTaskReceipt(state State, v rdptasks.Status) bool {
	if v.PID != 0 || v.Code == nil {
		return false
	}
	if state == Succeeded {
		return v.State == "succeeded" && *v.Code == 0 && v.Reason == "" &&
			v.Rows >= 1 && v.Rows <= 30 && validHash(v.SHA256) &&
			(v.Result == "demo_bat.txt" || v.Result == "demo_powershell.txt")
	}
	if state != Failed || v.Rows != 0 || v.Result != "" || v.SHA256 != "" {
		return false
	}
	switch v.State {
	case "stopped":
		return *v.Code == 20 && v.Reason == ""
	case "timed_out":
		return *v.Code == 20 && v.Reason == "deadline_exceeded"
	case "failed":
		return v.Reason == "invalid_report" || v.Reason == "process_error" || v.Reason == "policy_denied"
	}
	return false
}

func (l *Ledger) CompleteTask(owner string, op Operation, state State, v rdptasks.Status) (Operation, error) {
	v.PID = 0
	if op.Kind != "run_task" || !validTaskReceipt(state, v) {
		return Operation{}, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	tx, err := l.db.Begin()
	if err != nil {
		return Operation{}, ErrJournal
	}
	defer tx.Rollback()
	now := l.now().UnixMilli()
	r, err := tx.Exec("UPDATE operations SET state=?,updated=? WHERE owner=? AND id=? AND kind='run_task' AND state IN ('starting','unknown','running')", state, now, owner, op.ID)
	if err != nil {
		return Operation{}, ErrJournal
	}
	if n, err := r.RowsAffected(); err != nil || n != 1 {
		return Operation{}, ErrConflict
	}
	data, _ := json.Marshal(v)
	if _, err = tx.Exec("INSERT INTO task_receipts VALUES(?,?,?)", owner, op.ID, string(data)); err != nil || tx.Commit() != nil {
		return Operation{}, ErrJournal
	}
	op.State, op.Updated = state, now
	return op, nil
}

func (l *Ledger) TaskReceipt(owner string, op Operation) (rdptasks.Status, bool) {
	var data []byte
	var v rdptasks.Status
	if op.Kind != "run_task" || !op.Final() ||
		l.db.QueryRow("SELECT meta FROM task_receipts WHERE owner=? AND id=?", owner, op.ID).Scan(&data) != nil ||
		json.Unmarshal(data, &v) != nil || !validTaskReceipt(op.State, v) {
		return rdptasks.Status{}, false
	}
	return v, true
}
