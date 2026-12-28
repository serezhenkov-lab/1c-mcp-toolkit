package rdpops

import (
	"testing"

	"toolkit-proxy/internal/rdptasks"
)

func TestTaskReceiptRestart(t *testing.T) {
	zero, cancelled, failure := 0, 20, 1
	for _, v := range []rdptasks.Status{
		{State: "succeeded", Code: &zero, Rows: 3, Result: "demo_bat.txt", SHA256: Hash("report")},
		{State: "stopped", Code: &cancelled},
		{State: "timed_out", Code: &cancelled, Reason: "deadline_exceeded"},
		{State: "failed", Code: &failure, Reason: "process_error"},
	} {
		t.Run(v.State, func(t *testing.T) {
			dir, owner, key := t.TempDir(), Hash("A"), fresh(t)
			l := start(t, dir)
			op, _, err := l.Reserve(owner, key, "run_task", Hash("target"), Hash("fp"))
			if err != nil {
				t.Fatal(err)
			}
			state := Failed
			if v.State == "succeeded" {
				state = Succeeded
			}
			v.PID = 54321
			if _, err = l.CompleteTask(Hash("B"), op, state, v); err != ErrConflict {
				t.Fatal("wrong owner", err)
			}
			bad := v
			bad.Reason = "untrusted"
			if _, err = l.CompleteTask(owner, op, state, bad); err != ErrInvalid {
				t.Fatal("arbitrary text accepted")
			}
			if _, err = l.CompleteTask(owner, op, state, v); err != nil {
				t.Fatal(err)
			}
			l.Close()
			l = start(t, dir)
			op, run, err := l.Reserve(owner, key, "run_task", Hash("target"), Hash("fp"))
			got, ok := l.TaskReceipt(owner, op)
			if err != nil || run || op.State != state || !ok || got.PID != 0 || got.State != v.State || *got.Code != *v.Code ||
				got.Rows != v.Rows || got.SHA256 != v.SHA256 || got.Reason != v.Reason {
				t.Fatal(op, got, err)
			}
			if _, ok = l.TaskReceipt(Hash("B"), op); ok {
				t.Fatal("foreign receipt")
			}
			if _, err = l.db.Exec("DELETE FROM operations WHERE owner=? AND id=?", owner, key); err != nil {
				t.Fatal(err)
			}
			if _, ok = l.TaskReceipt(owner, op); ok {
				t.Fatal("orphaned receipt")
			}
		})
	}
}

func TestTaskReceiptAtomic(t *testing.T) {
	l, owner := start(t, t.TempDir()), Hash("A")
	op, _, err := l.Reserve(owner, fresh(t), "run_task", Hash("target"), Hash("fp"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.db.Exec("CREATE TRIGGER fail_receipt BEFORE INSERT ON task_receipts BEGIN SELECT RAISE(ABORT, 'full'); END"); err != nil {
		t.Fatal(err)
	}
	code := 20
	if _, err = l.CompleteTask(owner, op, Failed, rdptasks.Status{State: "stopped", Code: &code}); err != ErrJournal {
		t.Fatal(err)
	}
	if saved, err := l.Get(owner, op.ID); err != nil || saved.State != Starting {
		t.Fatal("partial commit", saved, err)
	}
	if _, _, err = l.Reserve(owner, fresh(t), "run_task", Hash("target"), Hash("fp")); err != ErrBusy {
		t.Fatal("expected held target", err)
	}
}
