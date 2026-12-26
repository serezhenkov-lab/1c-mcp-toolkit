package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func dispatchFixture(t *testing.T, root string) (*lane, *journal) {
	t.Helper()
	l := newLane("alpha")
	if err := os.MkdirAll(filepath.Join(root, l.name), 0700); err != nil {
		t.Fatal(err)
	}
	j, err := openJournal(filepath.Join(root, "operations.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.close)
	if err = l.startSession(root, j); err != nil {
		t.Fatal(err)
	}
	l.available.Store(true)
	return l, j
}

func fileJob(tool string) *job {
	return &job{id: uuid.NewString(), tool: tool, args: object{"n": json.Number("9007199254740993.01")}, done: make(chan object, 1)}
}

func dispatchCount(t *testing.T, j *journal, query string, want int) {
	t.Helper()
	var n int
	if err := j.db.QueryRow(query).Scan(&n); err != nil || n != want {
		t.Fatalf("%s: got %d, want %d: %v", query, n, want, err)
	}
}

func waitRequest(t *testing.T, l *lane, id string) string {
	t.Helper()
	path := filepath.Join(l.directory, id+".request.json")
	end := time.Now().Add(5 * time.Second)
	for time.Now().Before(end) {
		if _, err := os.Stat(path); err == nil {
			// send commits the published state before releasing the disk owner.
			l.owner.Lock()
			l.owner.Unlock()
			return path
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("missing request", id)
	return ""
}

func TestFileSlotsAndCancellation(t *testing.T) {
	l, j := dispatchFixture(t, t.TempDir())
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if _, err := l.send(cancelled, fileJob("execute_query")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)

	active := fileJob("execute_query")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sent := make(chan error, 1)
	go func() { _, err := l.send(ctx, active); sent <- err }()
	path := waitRequest(t, l, active.id)
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(data, []byte("9007199254740993.01")) {
		t.Fatal(err, string(data))
	}
	var hash, expiry string
	if err = j.db.QueryRow("SELECT fingerprint,expires_at FROM file_dispatch WHERE role='active' AND operation_id IS NULL").Scan(&hash, &expiry); err != nil || hash != fmt.Sprintf("%x", sha256.Sum256(data)) || len(expiry) != 14 {
		t.Fatal(err, hash, expiry)
	}
	cancel()
	if err := <-sent; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err = os.Rename(path, filepath.Join(l.directory, active.id+".running")); err != nil {
		t.Fatal(err)
	}
	control := fileJob("restart_1c_session")
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	go func() { _, err := l.send(ctx2, control); sent <- err }()
	waitRequest(t, l, control.id)
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='published'", 2)
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE role='control' AND risk='session'", 1)
	dispatchCount(t, j, "SELECT count(*) FROM operations", 0)
	for _, cmd := range []*job{control, active} {
		if err = publish(filepath.Join(l.directory, cmd.id+".response.json"), object{"id": cmd.id, "success": true}); err != nil {
			t.Fatal(err)
		}
		markClaim(t, l, cmd.id)
		if err = l.reconcile(filepath.Dir(filepath.Dir(l.directory)), j); err != nil {
			t.Fatal(err)
		}
	}
	if err = <-sent; err != nil {
		t.Fatal(err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='finished' AND cleaned=1", 2)
	if err = l.dispatch(context.Background(), active, moveRequest); err == nil {
		t.Fatal("duplicate publication")
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("request recreated")
	}
}

func TestFileOperationIdentity(t *testing.T) {
	l, j := dispatchFixture(t, t.TempDir())
	args := lookupArgs{RequestID: "once", Code: "test", ExecutionContext: "server", WaitTimeoutMS: 30000}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	snap, err := j.submit(ctx, l, args)
	if err != nil || snap["error"] != "timeout" || snap["operation_id"] != nil {
		t.Fatal("cancelled before acceptance", snap, err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM operations", 0)
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)

	// Reusing that unaccepted key is safe. Cancel the new caller only once
	// publication is confirmed, while it is still waiting for the result.
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		snap, err = j.submit(ctx, l, args)
	}()
	var id string
	until := time.After(5 * time.Second)
	for id == "" {
		select {
		case <-returned:
			t.Fatal("caller returned before cancellation", snap, err)
		case <-until:
			t.Fatal("publication timed out")
		case <-time.After(5 * time.Millisecond):
			l.mutex.Lock()
			if l.active != nil && l.active.dispatched {
				id = l.active.id
			}
			l.mutex.Unlock()
		}
	}
	cancel()
	select {
	case <-returned:
		if err != nil || snap["operation_id"] != id {
			t.Fatal("lost accepted operation", snap, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled caller did not return")
	}
	waitRequest(t, l, id)
	event := object{"id": id, "success": true, "lifecycle_event": "awaiting_approval", "lifecycle_seq": json.Number("1")}
	if !l.finish(event, "") {
		t.Fatal("approval")
	}
	retry, err := j.submit(context.Background(), l, args)
	if err != nil || retry["operation_id"] != id || retry["status"] != "awaiting_approval" {
		t.Fatal(retry, err)
	}
	conflict := args
	conflict.Code = "changed"
	if r, err := j.submit(context.Background(), l, conflict); err != nil || r["error"] != "request_conflict" {
		t.Fatal(r, err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE operation_id=id AND state='published'", 1)
	if err = publish(filepath.Join(l.directory, id+".response.json"), object{"id": id, "success": true, "data": 42}); err != nil {
		t.Fatal(err)
	}
	l.mutex.Lock()
	cmd := l.active
	l.mutex.Unlock()
	markClaim(t, l, cmd.id)
	if err = l.reconcile(filepath.Dir(filepath.Dir(l.directory)), j); err != nil {
		t.Fatal(err)
	}
	if _, err = j.db.Exec("UPDATE operations SET expires=0;UPDATE file_dispatch SET updated=0"); err != nil {
		t.Fatal(err)
	}
	if err = j.cleaned(l.name, filepath.Base(l.directory), id); err != nil {
		t.Fatal(err)
	}
	if _, err = j.sweep(); err != nil {
		t.Fatal(err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)
	l.available.Store(false)
	if r, err := j.submit(context.Background(), l, args); err != nil || r["operation_id"] != id || r["status"] != "result_expired" {
		t.Fatal(r, err)
	}
}

func TestDispatchMigrationAndQuotas(t *testing.T) {
	root := t.TempDir()
	// Copy a closed database with the pre-dispatch schema, including an expired key.
	legacy := filepath.Join(root, "legacy.sqlite3")
	old, err := sql.Open("sqlite", legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = old.Exec(`CREATE TABLE operations (
       id TEXT PRIMARY KEY,channel TEXT NOT NULL,request_key TEXT NOT NULL,fingerprint TEXT NOT NULL,
       tool TEXT NOT NULL,state TEXT NOT NULL,created REAL NOT NULL,updated REAL NOT NULL,expires REAL,
       result TEXT,result_bytes INTEGER NOT NULL DEFAULT 0,error_code TEXT,UNIQUE(channel,request_key));
       WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<10000)
       INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,expires)
       SELECT n,'alpha',n,'old','execute_code','succeeded',1,1,0 FROM seq;`); err != nil {
		t.Fatal(err)
	}
	if err = old.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "operations.sqlite3"), data, 0600); err != nil {
		t.Fatal(err)
	}
	l, j := dispatchFixture(t, root)
	if _, err = j.db.Exec(`WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<10005)
       INSERT INTO file_dispatch(channel,session,id,role,tool,risk,fingerprint,expires_at,state,created,updated,cleaned)
       SELECT 'alpha','old',n,'active','execute_query','query','digest','0',CASE WHEN n=1 THEN 'unknown' ELSE 'finished' END,
       1,CASE WHEN n<=3 THEN 1 ELSE unixepoch() END,n>2 FROM seq`); err != nil {
		t.Fatal(err)
	}
	if err = j.cleaned("alpha", "old", "3"); err != nil {
		t.Fatal(err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE cleaned=1", 10000)
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE id IN ('1','2')", 2)
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE id='3'", 0)
	if _, created, e := j.reserve(l, lookupArgs{RequestID: "new"}, "", nil); e != nil || !created {
		t.Fatal("expired results blocked admission", e)
	}
	// Historical keys must not consume the ordinary file queue.
	cmd := fileJob("execute_query")
	if err = l.dispatch(context.Background(), cmd, moveRequest); err != nil {
		t.Fatal(err)
	}
	j.close()
	j, err = openJournal(filepath.Join(root, "operations.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	if _, _, err = j.reserve(l, lookupArgs{RequestID: "1"}, "", nil); err == nil || err.Error() != "request_conflict" {
		t.Fatal(err)
	}
	snap, err := j.snapshot(l.name, "1")
	if err != nil || snap["status"] != "result_expired" {
		t.Fatal(snap, err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM operations", 10001)
	dispatchCount(t, j, "SELECT count(*) FROM operations WHERE request_key='new' AND state='unknown'", 1)
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='published'", 1)
	if err = j.checkOutstanding("other"); err != nil {
		t.Fatal(err)
	}
}

func TestDispatchStoreFailure(t *testing.T) {
	for _, phase := range []string{"intent", "published", "finished"} {
		t.Run(phase, func(t *testing.T) {
			l, j := dispatchFixture(t, t.TempDir())
			action := "UPDATE"
			if phase == "intent" {
				action = "INSERT"
			}
			if _, err := j.db.Exec("CREATE TRIGGER deny BEFORE " + action + " ON file_dispatch WHEN NEW.state='" + phase + "' BEGIN SELECT RAISE(ABORT,'unavailable'); END"); err != nil {
				t.Fatal(err)
			}
			args := lookupArgs{RequestID: "op", Code: "test", ExecutionContext: "server"}
			id, _, err := j.reserve(l, args, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			cmd := fileJob("execute_code")
			cmd.id, cmd.journal = id, j
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if phase == "finished" {
				if err := l.dispatch(ctx, cmd, moveRequest); err != nil {
					t.Fatal(err)
				}
				if err := l.receipt(evidence{id: cmd.id, sid: filepath.Base(l.directory), tracked: true, state: "published"}, object{"success": true, "id": cmd.id}, "legacy-test"); err == nil {
					t.Fatal("unexpected commit")
				}
				dispatchCount(t, j, "SELECT count(*) FROM operations WHERE state='running'", 1)
				dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='published'", 1)
				return
			}
			reply, err := l.send(ctx, cmd)
			if err != nil || reply["error"] != "operation_store_unavailable" || !l.isBlocked() {
				t.Fatal(reply, err)
			}
			if r, err := l.send(ctx, fileJob("execute_query")); err != nil || r["error"] != "file_channel_blocked" {
				t.Fatal(r, err)
			}
			paths, err := filepath.Glob(filepath.Join(l.directory, "*.request.json"))
			if err != nil {
				t.Fatal(err)
			}
			if phase == "intent" {
				if len(paths) != 0 {
					t.Fatal("request published without intent")
				}
				dispatchCount(t, j, "SELECT count(*) FROM operations WHERE state='queued'", 1)
				dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 0)
			} else {
				if len(paths) != 1 {
					t.Fatal(paths)
				}
				dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='intent'", 1)
			}
		})
	}
}

func TestDispatchCancellationBeforeMove(t *testing.T) {
	l, j := dispatchFixture(t, t.TempDir())
	cmd := fileJob("execute_query")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := l.dispatch(ctx, cmd, func(ctx context.Context, src, dest string) error {
		cancel()
		return moveRequest(ctx, src, dest)
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='cancelled'", 1)
	if _, err = os.Stat(filepath.Join(l.directory, cmd.id+".request.json")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err = l.dispatch(context.Background(), fileJob("get_metadata"), moveRequest); err != nil {
		t.Fatal(err)
	}
}

func TestDispatchCrash(t *testing.T) {
	args := lookupArgs{RequestID: "once", Code: "test", ExecutionContext: "server"}
	if phase := os.Getenv("TEST_DISPATCH_PHASE"); phase != "" {
		l, j := dispatchFixture(t, os.Getenv("TEST_DISPATCH_ROOT"))
		id, created, err := j.reserve(l, args, "", nil)
		if err != nil || !created {
			t.Fatal(err)
		}
		cmd := &job{id: id, journal: j, tool: "execute_code", args: object{"code": args.Code}}
		err = l.dispatch(context.Background(), cmd, func(ctx context.Context, src, dest string) error {
			if phase == "before" {
				os.Exit(23)
			}
			if err := moveRequest(ctx, src, dest); err != nil {
				return err
			}
			if phase == "after" {
				os.Exit(23)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		os.Exit(23)
	}
	for _, phase := range []string{"before", "after", "committed"} {
		t.Run(phase, func(t *testing.T) {
			root := t.TempDir()
			child := exec.Command(os.Args[0], "-test.run=^TestDispatchCrash$")
			child.Env = append(os.Environ(), "TEST_DISPATCH_ROOT="+root, "TEST_DISPATCH_PHASE="+phase)
			output, err := child.CombinedOutput()
			if child.ProcessState == nil || child.ProcessState.ExitCode() != 23 {
				t.Fatal(err, string(output))
			}
			j, err := openJournal(filepath.Join(root, "operations.sqlite3"))
			if err != nil {
				t.Fatal(err)
			}
			defer j.close()
			l := newLane("alpha")
			var id, sid, state string
			if err = j.db.QueryRow("SELECT id,session,state FROM file_dispatch WHERE id=operation_id").Scan(&id, &sid, &state); err != nil {
				t.Fatal(err)
			}
			if (phase == "committed" && state != "published") || (phase != "committed" && state != "intent") {
				t.Fatal(state)
			}
			for i := 0; i < 2; i++ {
				if err = l.startSession(root, j); err == nil || err.Error() != "file_dispatch_unresolved" {
					t.Fatal(err)
				}
				r, err := j.submit(context.Background(), l, args)
				if err != nil || r["operation_id"] != id || r["status"] != "unknown" {
					t.Fatal(r, err)
				}
			}
			matches, err := filepath.Glob(filepath.Join(root, l.name, "*", "*.request.json"))
			if err != nil {
				t.Fatal(err)
			}
			if phase == "before" && len(matches) != 0 || phase != "before" && (len(matches) != 1 || matches[0] != filepath.Join(root, l.name, sid, id+".request.json")) {
				t.Fatal(matches)
			}
			dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 1)
			dispatchCount(t, j, "SELECT count(*) FROM operations", 1)
		})
	}
}

func markClaim(t *testing.T, l *lane, id string) {
	t.Helper()
	prefix := filepath.Join(l.directory, id)
	if _, err := os.Stat(prefix + ".running"); os.IsNotExist(err) {
		if err = os.Rename(prefix+".request.json", prefix+".running"); err != nil {
			t.Fatal(err)
		}
	}
	if err := publish(prefix+".fence.json", object{"version": 1, "channel": l.name, "session": filepath.Base(l.directory), "id": id}); err != nil {
		t.Fatal(err)
	}
}
