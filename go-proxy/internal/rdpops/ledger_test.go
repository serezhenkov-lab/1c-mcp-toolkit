package rdpops

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func fresh(t *testing.T) string {
	v, e := uuid.NewV7()
	if e != nil {
		t.Fatal(e)
	}
	return v.String()
}
func start(t *testing.T, dir string) *Ledger {
	l, e := Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(l.Close)
	return l
}
func TestReserveOnce(t *testing.T) {
	dir := t.TempDir()
	l := start(t, dir)
	owner, id, target, fp := Hash("A"), fresh(t), Hash("A", "base"), Hash("id", "version")
	var count atomic.Int32
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			_, run, err := l.Reserve(owner, id, "start_1c", target, fp)
			if err != nil {
				t.Error(err)
			}
			if run {
				count.Add(1)
			}
		})
	}
	wg.Wait()
	if count.Load() != 1 {
		t.Fatal(count.Load())
	}
	if _, _, e := l.Reserve(owner, id, "start_1c", target, Hash("B")); e != ErrConflict {
		t.Fatal(e)
	}
	if _, e := l.Get(Hash("B"), id); e != ErrNotFound {
		t.Fatal(e)
	}
	if _, _, e := l.Reserve(owner, fresh(t), "start_1c", target, fp); e != ErrBusy {
		t.Fatal(e)
	}
	if _, e := l.Update(owner, id, Running); e != nil {
		t.Fatal(e)
	}
	if other, err := Open(dir); err != ErrJournal {
		if other != nil {
			other.Close()
		}
		t.Fatal("second owner")
	}
	if n, e := Unresolved(dir); e != nil || n != 1 {
		t.Fatal("live inventory", n, e)
	}
	if o, e := l.Get(owner, id); e != nil || o.State != Running {
		t.Fatal("live operation changed")
	}
	l.Close()
	l = start(t, dir)
	if o, run, e := l.Reserve(owner, id, "start_1c", target, fp); e != nil || run || o.State != Unknown {
		t.Fatal(o, e)
	}
	if _, _, e := l.Reserve(owner, fresh(t), "start_1c", target, fp); e != ErrBusy {
		t.Fatal(e)
	}
	if _, e := l.Update(owner, id, Succeeded); e != nil {
		t.Fatal(e)
	}
	if o, run, e := l.Reserve(owner, id, "start_1c", target, fp); e != nil || run || o.State != Succeeded {
		t.Fatal(o, e)
	}
	if _, e := l.Update(owner, id, Unknown); e != ErrConflict {
		t.Fatal(e)
	}
}
func TestFullFailureAndReview(t *testing.T) {
	dir := t.TempDir()
	l := start(t, dir)
	l.quota = 1
	a, target, k := Hash("a"), Hash("t"), fresh(t)
	fp := Hash("b", "version")
	if _, ok, e := l.Reserve(a, k, "run_task", target, fp); !ok || e != nil {
		t.Fatal(e)
	}
	if _, ok, e := l.Reserve(a, fresh(t), "run_task", Hash("z"), fp); ok || e != ErrFull {
		t.Fatal(e)
	}
	if _, e := l.Get(a, k); e != nil {
		t.Fatal(e)
	}
	if _, e := l.Update(a, k, Reviewed); e != ErrConflict {
		t.Fatal(e)
	}
	if _, e := l.Update(a, k, Unknown); e != nil {
		t.Fatal(e)
	}
	if _, e := l.Update(a, k, Reviewed); e != nil {
		t.Fatal(e)
	}
	if rows, e := l.Pending(a); e != nil || len(rows) != 0 {
		t.Fatal(rows, e)
	}
	if _, ok, e := l.Reserve(a, fresh(t), "run_task", target, "/P TestSensitive"); ok || e != ErrInvalid {
		t.Fatal(e)
	}
	if _, ok, e := l.Reserve(a, fresh(t), "pwd=Test%53ensitive", target, fp); ok || e != ErrInvalid {
		t.Fatal(e)
	}
	l.now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	if _, ok, e := l.Reserve(a, k, "run_task", target, fp); ok || e != ErrInvalid {
		t.Fatal(e)
	}
	l.now = time.Now
	l.Close()
	if _, ok, e := l.Reserve(a, fresh(t), "run_task", target, fp); ok || e != ErrJournal {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(filepath.Join(dir, "operations.db"))
	if e != nil || bytes.Contains(raw, []byte("TestSensitive")) || bytes.Contains(raw, []byte("Test%53ensitive")) {
		t.Fatal("secret persisted")
	}
}

func TestFileReceiptUpgradeAndRetention(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "operations.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if _, err := old.Exec(`CREATE TABLE operations(
 owner TEXT NOT NULL,id TEXT NOT NULL,kind TEXT NOT NULL,target TEXT NOT NULL,
 fingerprint TEXT NOT NULL,state TEXT NOT NULL,updated INTEGER NOT NULL,
 PRIMARY KEY(owner,id))`); err != nil {
		t.Fatal(err)
	}
	a, b, id, fp, target := Hash("A"), Hash("B"), fresh(t), Hash("fp"), Hash("target")
	legacy := func() {
		t.Helper()
		if _, err := old.Exec("INSERT INTO operations VALUES(?,?,?,?,?,?,?)", b, id, "upload", target, fp, Succeeded, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	legacy()
	l := start(t, dir)
	if _, first, err := l.Reserve(a, id, "download", target, fp); err != nil || !first {
		t.Fatal(err)
	}
	if _, err := l.Update(a, id, Running); err != nil {
		t.Fatal(err)
	}
	if err := l.CompleteTransfer(a, id, 0, Hash("empty")); err != nil {
		t.Fatal(err)
	}
	l.Close()
	l = start(t, dir)
	o, first, err := l.Reserve(a, id, "download", target, fp)
	if size, sum, ok := o.FileReceipt(); err != nil || first || !ok || size != 0 || sum != Hash("empty") {
		t.Fatal("empty receipt", o, first, err)
	}
	if err := l.CompleteTransfer(a, id, 99, Hash("different")); err != ErrConflict {
		t.Fatal("receipt overwritten", err)
	}
	o, err = l.Get(b, id)
	if _, _, ok := o.FileReceipt(); err != nil || o.State != Succeeded || ok {
		t.Fatal("receipt crossed owners or leaked to a legacy row", o, err)
	}
	l.Close()
	// A rollback to a previous binary can still prune records and insert
	// operations without knowing about the extra table.
	if _, err := old.Exec("DELETE FROM operations WHERE updated<? AND state='succeeded'", time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := old.QueryRow("SELECT count(*) FROM file_receipts").Scan(&n); err != nil || n != 0 {
		t.Fatal("orphaned receipt", n, err)
	}
	legacy()
}

func TestFileReceiptAtomicity(t *testing.T) {
	l := start(t, t.TempDir())
	owner, id, target, fp := Hash("owner"), fresh(t), Hash("target"), Hash("fp")
	if _, _, err := l.Reserve(owner, id, "upload", target, fp); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Update(owner, id, Running); err != nil {
		t.Fatal(err)
	}
	for _, v := range []struct {
		size int64
		sum  string
	}{{-1, Hash("abc")}, {3, "private-filename.xml"}} {
		if err := l.CompleteTransfer(owner, id, v.size, v.sum); err != ErrInvalid {
			t.Fatal(err)
		}
	}
	if _, err := l.db.Exec(`CREATE TRIGGER reject_receipt BEFORE INSERT ON file_receipts BEGIN SELECT RAISE(FAIL,'test fault'); END`); err != nil {
		t.Fatal(err)
	}
	if err := l.CompleteTransfer(owner, id, 3, Hash("abc")); err != ErrJournal {
		t.Fatal(err)
	}
	o, err := l.Get(owner, id)
	if _, _, ok := o.FileReceipt(); err != nil || o.State != Running || ok {
		t.Fatal("partially committed", o, err)
	}
	if _, _, err := l.Reserve(owner, fresh(t), "upload", target, fp); err != ErrBusy {
		t.Fatal("target released after journal failure", err)
	}
	if _, err := l.db.Exec("DROP TRIGGER reject_receipt"); err != nil {
		t.Fatal(err)
	}
	if err := l.CompleteTransfer(owner, id, 3, Hash("abc")); err != nil {
		t.Fatal(err)
	}
	other := fresh(t)
	if _, _, err := l.Reserve(owner, other, "start_1c", target, fp); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Update(owner, other, Running); err != nil {
		t.Fatal(err)
	}
	if err := l.CompleteTransfer(owner, other, 3, Hash("abc")); err != ErrConflict {
		t.Fatal("file receipt accepted for a process", err)
	}
}
