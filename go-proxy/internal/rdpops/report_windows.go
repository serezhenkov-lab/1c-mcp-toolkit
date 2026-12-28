package rdpops

import (
	"encoding/json"
	"slices"
	"strings"

	"toolkit-proxy/internal/rdpreport"
)

// Record immutable content addresses, never definitions, paths or field values.
// Changing a definition requires a new version, even across a rollback.
func (l *Ledger) PinReports(defs []rdpreport.Descriptor) error {
	if len(defs) == 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	tx, e := l.db.Begin()
	if e != nil {
		return ErrJournal
	}
	defer tx.Rollback()
	for _, d := range defs {
		if d.Validate() != nil {
			return ErrInvalid
		}
		key := Hash("report", d.ID, d.Version)
		if _, e = tx.Exec("INSERT OR IGNORE INTO report_versions VALUES(?,?)", key, d.Revision); e != nil {
			return ErrJournal
		}
		var hash string
		if tx.QueryRow("SELECT revision FROM report_versions WHERE slot=?", key).Scan(&hash) != nil || hash != d.Revision {
			return ErrConflict
		}
	}
	var n int
	if tx.QueryRow("SELECT COUNT(*) FROM report_versions").Scan(&n) != nil || n > 1024 {
		return ErrFull
	}
	if tx.Commit() != nil {
		return ErrJournal
	}
	return nil
}

func (l *Ledger) SaveReport(owner, id string, proof []string, meta rdpreport.Result) error {
	if len(proof) > 8 || !meta.Valid() {
		return ErrInvalid
	}
	for _, p := range proof {
		if !validHash(p) {
			return ErrInvalid
		}
	}
	b, _ := json.Marshal(meta)
	// A retry may observe the original result but must not replace its proofs.
	v, e := l.db.Exec(`INSERT INTO report_receipts(owner,id,proof,meta)
 SELECT owner,id,?,? FROM operations WHERE owner=? AND id=? AND kind='run_report'
 ON CONFLICT(owner,id) DO UPDATE SET meta=excluded.meta`, strings.Join(proof, ","), string(b), owner, id)
	if e != nil {
		return ErrJournal
	}
	if n, e := v.RowsAffected(); e != nil || n != 1 {
		return ErrJournal
	}
	return nil
}
func (l *Ledger) Report(owner, id string) (rdpreport.Result, []string, error) {
	var proof string
	var data []byte
	var v rdpreport.Result
	if l.db.QueryRow("SELECT proof,meta FROM report_receipts WHERE owner=? AND id=?", owner, id).Scan(&proof, &data) != nil || json.Unmarshal(data, &v) != nil || !v.Valid() {
		return rdpreport.Result{}, nil, ErrJournal
	}
	return v, strings.Split(proof, ","), nil
}

// Accept exactly the original choices, including explicitly supplied defaults.
func (l *Ledger) MatchReport(owner, id, proof string) bool {
	_, proofs, e := l.Report(owner, id)
	return e == nil && validHash(proof) && slices.Contains(proofs, proof)
}
