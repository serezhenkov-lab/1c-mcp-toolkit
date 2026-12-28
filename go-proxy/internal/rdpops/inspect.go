package rdpops

import (
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
)

// Unresolved is read-only. Running the installer or asking for status must
// never perform startup recovery against a live agent.
func Unresolved(dir string) (int, error) {
	path := filepath.Join(dir, "operations.db")
	info, e := os.Lstat(path)
	if errors.Is(e, os.ErrNotExist) {
		return 0, nil
	}
	if e != nil || !info.Mode().IsRegular() {
		return 0, ErrJournal
	}
	u := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(path), RawQuery: "mode=ro"}
	db, e := sql.Open("sqlite", u.String())
	if e != nil {
		return 0, ErrJournal
	}
	defer db.Close()
	var n int
	if db.QueryRow("SELECT count(*) FROM operations WHERE state IN ('starting','running','waiting_user','unknown')").Scan(&n) != nil {
		return 0, ErrJournal
	}
	return n, nil
}

// Manual review is a deliberate local action. Never reissue a lost request.
func Review(dir, owner, id string) error {
	if !ValidID(id) || !validHash(owner) {
		return ErrInvalid
	}
	if _, err := os.Stat(filepath.Join(dir, "operations.db")); err != nil {
		return ErrJournal
	}
	db, e := sql.Open("sqlite", filepath.Join(dir, "operations.db"))
	if e != nil {
		return ErrJournal
	}
	defer db.Close()
	r, e := db.Exec("UPDATE operations SET state='reviewed',updated=unixepoch()*1000 WHERE owner=? AND id=? AND state='unknown'", owner, id)
	if e != nil {
		return ErrJournal
	}
	if n, e := r.RowsAffected(); e != nil || n != 1 {
		return ErrConflict
	}
	return nil
}
