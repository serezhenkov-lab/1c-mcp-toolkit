package rdpterminal

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdptasks"
)

const syntheticPassword = "sample-test +;=Ж%"

// Every runtime.start is simulated. The operation ledger and SQL writes are real.
type simulatedProcess struct {
	status atomic.Value
	closed atomic.Bool
}

func (p *simulatedProcess) Status() rdplaunch.Status { return p.status.Load().(rdplaunch.Status) }
func (p *simulatedProcess) Close() error             { p.closed.Store(true); return nil }

func nextID(t *testing.T) string {
	t.Helper()
	v, e := uuid.NewV7()
	if e != nil {
		t.Fatal(e)
	}
	return v.String()
}

func testLaunch(t *testing.T) Action {
	return Action{ID: nextID(t), SelectVersion: rdpops.Hash("selection"), Start: &rdplaunch.Request{
		ID: "6beaf241-a18b-42da-bb89-04623d745a80", Target: rdpops.Hash("db"), Version: "8.3.27.2325",
		Client: "1cv8", Mode: "enterprise", Auth: "password", User: "SyntheticUser", Password: syntheticPassword,
	}}
}

type jobStand struct {
	t      *testing.T
	dir    string
	r      *runtime
	starts atomic.Int32
}

func openJobs(t *testing.T) *jobStand {
	t.Helper()
	s := &jobStand{t: t, dir: t.TempDir()}
	s.restart()
	t.Cleanup(s.close)
	return s
}

func (s *jobStand) close() {
	if s.r != nil {
		s.r.close()
		s.r.log.Close()
		s.r = nil
	}
}

func (s *jobStand) restart() {
	s.t.Helper()
	s.close()
	ledger, e := rdpops.Open(s.dir)
	if e != nil {
		s.t.Fatal(e)
	}
	s.r = newRuntime(rdplaunch.Config{TestOnly: true}, ledger)
	s.r.start = func(ctx context.Context, cfg rdplaunch.Config, q rdplaunch.Request) (process, error) {
		if cfg.Guard == nil || !cfg.Guard() || ctx.Err() != nil {
			return nil, rdplaunch.ErrDenied
		}
		p := &simulatedProcess{}
		p.status.Store(rdplaunch.Status{PID: uint32(s.starts.Add(1)), State: "running"})
		return p, nil
	}
}

func (s *jobStand) process(owner, id string) *simulatedProcess {
	s.t.Helper()
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	p, ok := s.r.jobs[owner+id].process.(*simulatedProcess)
	if !ok {
		s.t.Fatal("no simulated process")
	}
	return p
}

func assertSanitized(t *testing.T, b []byte) {
	t.Helper()
	for _, text := range []string{syntheticPassword, url.QueryEscape(syntheticPassword), url.PathEscape(syntheticPassword),
		base64.StdEncoding.EncodeToString([]byte(syntheticPassword)), "SyntheticUser", "/P ", "pwd=", ".v8-project.json"} {
		if bytes.Contains(b, []byte(text)) {
			t.Fatal("launch data disclosed")
		}
	}
}

func (s *jobStand) call(owner, method string, body any, live func() bool, want error) json.RawMessage {
	s.t.Helper()
	b, e := json.Marshal(body)
	if e != nil {
		s.t.Fatal(e)
	}
	if live == nil {
		live = func() bool { return true }
	}
	reply, e := s.r.handle(s.t.Context(), owner, method, b, live)
	if e != nil {
		assertSanitized(s.t, []byte(e.Error()))
	}
	assertSanitized(s.t, reply)
	if !errors.Is(e, want) || e != nil && len(reply) != 0 {
		s.t.Fatalf("%s: expected %v, got %v", method, want, e)
	}
	return reply
}

func (s *jobStand) expect(owner, method string, body any, state rdpops.State) Report {
	s.t.Helper()
	b := s.call(owner, method, body, nil, nil)
	var report Report
	if e := json.Unmarshal(b, &report); e != nil || report.Operation.State != state {
		s.t.Fatalf("%s: expected %s, got %s (%v)", method, state, report.Operation.State, e)
	}
	return report
}

func TestRuntimeTaskStagingRefusal(t *testing.T) {
	s := openJobs(t)
	missing := filepath.Join(s.dir, "unavailable")
	t.Setenv("TMP", missing)
	t.Setenv("TEMP", missing)
	owner := rdpops.Hash("demo-owner")
	a := Action{ID: nextID(t), Task: &rdptasks.Request{Name: "demo_bat", Count: 3}}
	r := s.expect(owner, "run_task", a, rdpops.Rejected)
	if r.Task == nil || r.Task.State != "rejected" || r.Task.Reason != "task_staging_failed" || r.Task.PID != 0 || r.Task.Code != nil {
		t.Fatal("missing or inconsistent refusal")
	}
	raw, err := json.Marshal(r)
	if err != nil || bytes.Contains(raw, []byte("unavailable")) {
		t.Fatal("temporary path disclosed")
	}
	if err := os.Mkdir(missing, 0700); err != nil {
		t.Fatal(err)
	}
	s.expect(owner, "run_task", a, rdpops.Rejected)
	if string(s.call(owner, "list_processes", nil, nil, nil)) != "[]" {
		t.Fatal("a rejected action started a process")
	}
}

func TestRuntimeConcurrentReplay(t *testing.T) {
	s := openJobs(t)
	owner, a := rdpops.Hash("A"), testLaunch(t)
	data, e := json.Marshal(a)
	if e != nil {
		t.Fatal(e)
	}
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			<-gate
			b, e := s.r.handle(t.Context(), owner, "start_1c", data, func() bool { return true })
			var report Report
			if e != nil || json.Unmarshal(b, &report) != nil || report.Operation.ID != a.ID || report.Operation.State != rdpops.Running ||
				report.Process == nil || report.Process.PID != 1 {
				t.Error("wrong replay")
			}
		})
	}
	close(gate)
	wg.Wait()
	// A changed password is not part of a persisted launch fingerprint.
	a.Start.Password = "replacement"
	s.expect(owner, "start_1c", a, rdpops.Running)
	a.Start.User = "Another user"
	s.call(owner, "start_1c", a, nil, rdpops.ErrConflict)
	a.ID = nextID(t)
	s.call(owner, "start_1c", a, nil, rdpops.ErrBusy)
	a.Start.ID = "cc6b27a2-3340-4c7a-a2c7-b19be6c24ec9"
	s.call(owner, "start_1c", a, nil, rdpops.ErrBusy)
	if n := s.starts.Load(); n != 1 {
		t.Fatal("launches", n)
	}
	s.close()
	b, e := os.ReadFile(filepath.Join(s.dir, "operations.db"))
	if e != nil {
		t.Fatal(e)
	}
	assertSanitized(t, b)
}

func TestRuntimeDebugCleanup(t *testing.T) {
	for _, tc := range []struct {
		debug string
		state rdpops.State
	}{{"stopped", rdpops.Succeeded}, {"abnormal_exit", rdpops.Failed}, {"unverified", rdpops.Failed}} {
		s := openJobs(t)
		owner, a := rdpops.Hash("debug"), testLaunch(t)
		a.Start.Debug = true
		s.call(owner, "start_1c", a, nil, rdplink.ErrDenied)
		a.Start.Toolkit = "dvc"
		a.Start.Channel = "lab"
		s.expect(owner, "ensure_toolkit", a, rdpops.Running)
		s.expect(owner, "ensure_toolkit", a, rdpops.Running)
		a.Start.Debug = false
		s.call(owner, "ensure_toolkit", a, nil, rdpops.ErrConflict)
		if s.starts.Load() != 1 {
			t.Fatal("duplicate debug launch")
		}
		code := uint32(0)
		s.process(owner, a.ID).status.Store(rdplaunch.Status{State: "exited", ExitCode: &code, Debug: tc.debug})
		s.expect(owner, "task_status", a.ID, tc.state)
	}
}

func TestRuntimeOwnersAndStop(t *testing.T) {
	s := openJobs(t)
	alice, bob := rdpops.Hash("A"), rdpops.Hash("B")
	a := testLaunch(t)
	s.expect(alice, "start_1c", a, rdpops.Running)
	s.call(bob, "task_status", a.ID, nil, rdpops.ErrNotFound)
	s.call(bob, "start_1c", a, nil, rdpops.ErrBusy)
	s.expect(bob, "stop_process", Action{ID: nextID(t), Stop: a.ID}, rdpops.Rejected)
	s.expect(alice, "stop_process", Action{ID: nextID(t), Stop: a.ID}, rdpops.Rejected)
	s.call(alice, "stop_process", Action{ID: nextID(t), Stop: "1"}, nil, rdplink.ErrDenied)
	if s.process(alice, a.ID).closed.Load() {
		t.Fatal("1C process released on stop")
	}
	a.Start.Target = rdpops.Hash("different")
	s.call(alice, "start_1c", a, nil, rdpops.ErrConflict)
	s.expect(bob, "start_1c", a, rdpops.Running)
	for owner, pid := range map[string]uint32{alice: 1, bob: 2} {
		report := s.expect(owner, "task_status", a.ID, rdpops.Running)
		if report.Process == nil || report.Process.PID != pid {
			t.Fatal("wrong process owner")
		}
		var rows []Report
		b := s.call(owner, "list_processes", nil, nil, nil)
		if json.Unmarshal(b, &rows) != nil || len(rows) != 1 || rows[0].Process == nil || rows[0].Process.PID != pid {
			t.Fatal("process listing leaked")
		}
	}
}

func TestRuntimeReportOwnershipAndRestart(t *testing.T) {
	s := openJobs(t)
	alice, bob := rdpops.Hash("A"), rdpops.Hash("B")
	a := Action{ID: nextID(t), Task: &rdptasks.Request{Name: "demo_bat", Count: 30}}
	run := s.expect(alice, "run_task", a, rdpops.Running)
	if run.Task == nil || run.Task.PID == 0 {
		t.Fatal("missing live child")
	}
	s.expect(bob, "stop_process", Action{ID: nextID(t), Stop: a.ID}, rdpops.Rejected)
	stop := Action{ID: nextID(t), Stop: a.ID}
	if _, err := s.r.log.Update(alice, a.ID, rdpops.Unknown); err != nil {
		t.Fatal(err)
	}
	s.expect(alice, "stop_process", stop, rdpops.Rejected)
	observed := s.expect(alice, "task_status", a.ID, rdpops.Running)
	if observed.Task == nil || observed.Task.PID != run.Task.PID {
		t.Fatal("lost original child")
	}
	s.expect(alice, "stop_process", Action{ID: nextID(t), Stop: a.ID}, rdpops.Succeeded)
	// Do not poll the launch first. The stop reply may be the last frame
	// received before the user exits the agent.
	if op, err := s.r.log.Get(alice, a.ID); err != nil || op.State != rdpops.Failed {
		t.Errorf("stop acknowledged before saving the launch outcome: %v %v", op, err)
	}
	s.restart()
	for _, v := range []Report{s.expect(alice, "task_status", a.ID, rdpops.Failed), s.expect(alice, "run_task", a, rdpops.Failed)} {
		if v.Task == nil || v.Task.PID != 0 || v.Task.State != "stopped" || v.Task.Code == nil || *v.Task.Code != 20 {
			t.Fatal("missing stopped receipt", v)
		}
	}
	s.expect(alice, "stop_process", Action{ID: nextID(t), Stop: a.ID}, rdpops.Rejected)
	s.call(bob, "task_status", a.ID, nil, rdpops.ErrNotFound)
}

func TestRuntimeExitBeforeLastPoll(t *testing.T) {
	s := openJobs(t)
	owner, a := rdpops.Hash("A"), testLaunch(t)
	s.expect(owner, "start_1c", a, rdpops.Running)
	p := s.process(owner, a.ID)
	code := uint32(0)
	p.status.Store(rdplaunch.Status{PID: 1, State: "exited", ExitCode: &code})
	s.restart()
	if v := s.expect(owner, "start_1c", a, rdpops.Succeeded); v.Process != nil || s.starts.Load() != 1 || !p.closed.Load() {
		t.Fatal("last exit lost or reissued")
	}
}

func TestRuntimeDialog(t *testing.T) {
	s := openJobs(t)
	owner, a := rdpops.Hash("A"), testLaunch(t)
	s.expect(owner, "start_1c", a, rdpops.Running)
	p := s.process(owner, a.ID)
	p.status.Store(rdplaunch.Status{PID: 1, State: "running", Window: true, Dialog: true})
	report := s.expect(owner, "task_status", a.ID, rdpops.Waiting)
	if report.Process == nil || !report.Process.Dialog {
		t.Fatal("missing dialog")
	}
	s.expect(owner, "start_1c", a, rdpops.Waiting)
	p.status.Store(rdplaunch.Status{PID: 1, State: "running", Window: true})
	s.expect(owner, "task_status", a.ID, rdpops.Running)
}

// Use the real terminal journal and a simulated 1C process. Check both
// transient SQLite files during the launch and the closed journal on disk.
func TestRuntimeLaunchFootprint(t *testing.T) {
	s := openJobs(t)
	owner, a := rdpops.Hash("A"), testLaunch(t)
	check := func() {
		t.Helper()
		found := false
		err := filepath.WalkDir(s.dir, func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			if strings.EqualFold(entry.Name(), ".v8-project.json") {
				t.Fatal("unexpected registry in the agent profile")
			}
			// The ledger exclusively owns this lock until close.
			if entry.Name() == "operations.lock" && s.r != nil {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			found = found || entry.Name() == "operations.db" && len(b) > 0
			assertSanitized(t, b)
			return nil
		})
		if err != nil || !found {
			t.Fatal("cannot verify agent journal", err)
		}
	}
	s.expect(owner, "start_1c", a, rdpops.Running)
	check()
	s.expect(owner, "start_1c", a, rdpops.Running)
	s.expect(owner, "task_status", a.ID, rdpops.Running)
	if s.starts.Load() != 1 {
		t.Fatal("launch repeated")
	}
	s.close()
	check()
}

func TestRuntimeExitedBeforeReply(t *testing.T) {
	failure, success := uint32(5), uint32(0)
	for _, tc := range []struct {
		name  string
		code  *uint32
		state rdpops.State
	}{
		{"nonzero", &failure, rdpops.Failed}, {"missing", nil, rdpops.Failed}, {"zero", &success, rdpops.Succeeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openJobs(t)
			owner, a := rdpops.Hash("A"), testLaunch(t)
			start := s.r.start
			s.r.start = func(ctx context.Context, cfg rdplaunch.Config, q rdplaunch.Request) (process, error) {
				p, e := start(ctx, cfg, q)
				if e == nil {
					p.(*simulatedProcess).status.Store(rdplaunch.Status{PID: 1, State: "exited", ExitCode: tc.code})
				}
				return p, e
			}
			s.expect(owner, "start_1c", a, tc.state)
			s.expect(owner, "task_status", a.ID, tc.state)
			s.restart()
			if got := s.expect(owner, "start_1c", a, tc.state); got.Process != nil || s.starts.Load() != 1 {
				t.Fatal("replayed completed job")
			}
		})
	}
}

func TestRuntimeLossRestartAndReview(t *testing.T) {
	for _, mode := range []string{"lost_handle", "restart"} {
		t.Run(mode, func(t *testing.T) {
			s := openJobs(t)
			owner, a := rdpops.Hash("A"), testLaunch(t)
			a.Start.Toolkit, a.Start.Channel = "dvc", "test"
			s.expect(owner, "ensure_toolkit", a, rdpops.Running)
			p := s.process(owner, a.ID)
			if e := rdpops.Review(s.dir, owner, a.ID); e != rdpops.ErrConflict {
				t.Fatal("reviewed a running launch")
			}
			if mode == "lost_handle" {
				p.status.Store(rdplaunch.Status{State: "unknown"})
				s.expect(owner, "task_status", a.ID, rdpops.Unknown)
			}
			s.restart()
			if !p.closed.Load() {
				t.Fatal("retained stale handle")
			}
			if report := s.expect(owner, "ensure_toolkit", a, rdpops.Unknown); report.Process != nil {
				t.Fatal("reopened by PID")
			}
			s.expect(owner, "stop_process", Action{ID: nextID(t), Stop: a.ID}, rdpops.Rejected)
			next := a
			next.ID = nextID(t)
			s.call(owner, "ensure_toolkit", next, nil, rdpops.ErrBusy)
			if e := rdpops.Review(s.dir, rdpops.Hash("B"), a.ID); e != rdpops.ErrConflict {
				t.Fatal("foreign review")
			}
			if e := rdpops.Review(s.dir, owner, a.ID); e != nil {
				t.Fatal(e)
			}
			if e := rdpops.Review(s.dir, owner, a.ID); e != rdpops.ErrConflict {
				t.Fatal("repeated review")
			}
			s.expect(owner, "ensure_toolkit", a, rdpops.Reviewed)
			if s.starts.Load() != 1 {
				t.Fatal("review repeated the effect")
			}
			s.expect(owner, "ensure_toolkit", next, rdpops.Running)
			if s.starts.Load() != 2 {
				t.Fatal("new key did not launch after review")
			}
		})
	}
}

func TestRuntimeDenialAndRedaction(t *testing.T) {
	s := openJobs(t)
	owner := rdpops.Hash("A")
	a := testLaunch(t)
	a.Start.Toolkit, a.Start.Port = "embedded", 6031
	s.call(owner, "ensure_toolkit", a, nil, rdplink.ErrDenied)
	s.call(owner, "start_1c", a, nil, rdplink.ErrDenied)
	if _, e := s.r.log.Get(owner, a.ID); e != rdpops.ErrNotFound {
		t.Fatal("remote request for embedded mode admitted")
	}
	for _, allowedChecks := range []int{0, 1} {
		a := testLaunch(t)
		calls := 0
		live := func() bool { calls++; return calls <= allowedChecks }
		s.call(owner, "start_1c", a, live, nil)
		s.expect(owner, "start_1c", a, rdpops.Rejected)
		if calls <= allowedChecks || s.starts.Load() != 0 {
			t.Fatal("no final authorization check")
		}
	}
	s.r.start = func(context.Context, rdplaunch.Config, rdplaunch.Request) (process, error) {
		return nil, errors.New("mock /P " + syntheticPassword + " pwd=" + url.QueryEscape(syntheticPassword) +
			" " + url.PathEscape(syntheticPassword) + " " + base64.StdEncoding.EncodeToString([]byte(syntheticPassword)))
	}
	s.expect(owner, "start_1c", testLaunch(t), rdpops.Rejected)
	s.close()
	b, e := os.ReadFile(filepath.Join(s.dir, "operations.db"))
	if e != nil {
		t.Fatal(e)
	}
	assertSanitized(t, b)
}

func TestRuntimeWriteFailure(t *testing.T) {
	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			s := openJobs(t)
			owner, a := rdpops.Hash("A"), testLaunch(t)
			// A failure on the durable intent must prevent creation. A failure
			// on the next state must retain the target across startup recovery.
			db, e := sql.Open("sqlite", filepath.Join(s.dir, "operations.db"))
			if e != nil {
				t.Fatal(e)
			}
			defer db.Close()
			block := "INSERT"
			if phase == "after" {
				block = "UPDATE"
			}
			if _, e := db.Exec("CREATE TRIGGER reject_write BEFORE " + block + " ON operations BEGIN SELECT RAISE(FAIL,'test fault'); END;"); e != nil {
				t.Fatal(e)
			}
			s.call(owner, "start_1c", a, nil, rdpops.ErrJournal)
			s.close()
			if _, e := db.Exec("DROP TRIGGER reject_write"); e != nil {
				t.Fatal(e)
			}
			s.restart()
			if phase == "before" {
				if s.starts.Load() != 0 {
					t.Fatal("unrecorded launch")
				}
				s.expect(owner, "start_1c", a, rdpops.Running)
			} else {
				s.expect(owner, "start_1c", a, rdpops.Unknown)
				a.ID = nextID(t)
				s.call(owner, "start_1c", a, nil, rdpops.ErrBusy)
			}
			if s.starts.Load() != 1 {
				t.Fatal("effect count after recovery", s.starts.Load())
			}
		})
	}
}
