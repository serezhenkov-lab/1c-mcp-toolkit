// Package rdptasks runs two fixed noninteractive demonstration reports.
// The caller authorizes the operation and owns its durable identity.
package rdptasks

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

var (
	ErrDenied = errors.New("task_denied")
	ErrStage  = errors.New("task_staging_failed")
	ErrStart  = errors.New("task_start_failed")
	ErrPolicy = errors.New("task_policy_denied")
)

type Request struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type Status struct {
	State  string `json:"state"`
	PID    uint32 `json:"pid,omitempty"`
	Code   *int   `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
	Rows   int    `json:"rows"`
	Result string `json:"result,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

type Task struct {
	mu         sync.Mutex
	status     Status
	stop, done chan struct{}
}

func (t *Task) Done() <-chan struct{} { return t.done }
func (t *Task) Status() Status {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.status
	if s.Code != nil {
		code := *s.Code
		s.Code = &code
	}
	return s
}

// Stop revokes future row permits through this child's private stdin pipe.
// There is no process lookup, console event, forced exit or window interaction.
func (t *Task) Stop() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status.State != "running" {
		return ErrDenied
	}
	t.status.State = "stopping"
	close(t.stop)
	return nil
}

// Start only consults ctx before creation. Losing the connection does not
// cancel a job. No string from Request ever becomes a command or a path.
func Start(ctx context.Context, r Request) (*Task, error) {
	return StartChecked(ctx, r, nil)
}

// StartChecked rechecks live authorization after staging and just before creation.
func StartChecked(ctx context.Context, r Request, live func() bool) (*Task, error) {
	return start(ctx, r, time.Second, 45*time.Second, live)
}

func start(ctx context.Context, r Request, interval, limit time.Duration, live func() bool) (*Task, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	if r.Count < 1 || r.Count > 30 {
		return nil, ErrDenied
	}
	system, e := windows.GetSystemDirectory()
	if e != nil {
		return nil, ErrStart
	}
	count := strconv.Itoa(r.Count)
	var cmd *exec.Cmd
	var s *stage
	switch r.Name {
	case "demo_bat":
		s, e = prepare("demo.bat", batch)
		cmd = exec.Command(filepath.Join(system, "cmd.exe"), "/d", "/q", "/e:on", "/v:off", "/c", `.\demo.bat`, count)
	case "demo_powershell":
		s, e = prepare("demo.ps1", powershell)
		cmd = exec.Command(filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoProfile", "-NonInteractive", "-File", `.\demo.ps1`, count)
	default:
		return nil, ErrDenied
	}
	if e != nil {
		return nil, e
	}
	var diagnostics limitedErrors
	cmd.Dir = s.dir
	cmd.Stdout = s.report
	cmd.Stderr = &diagnostics
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	reader, input, e := os.Pipe()
	if e != nil {
		s.close()
		return nil, ErrStart
	}
	cmd.Stdin = reader
	defer reader.Close()
	if live != nil && !live() {
		input.Close()
		s.close()
		return nil, ErrDenied
	}
	if e = ctx.Err(); e != nil {
		input.Close()
		s.close()
		return nil, e
	}
	if e = cmd.Start(); e != nil {
		input.Close()
		s.close()
		if errors.Is(e, windows.ERROR_ACCESS_DISABLED_BY_POLICY) {
			return nil, ErrPolicy
		}
		return nil, ErrStart
	}
	t := &Task{status: Status{PID: uint32(cmd.Process.Pid), State: "running"}, stop: make(chan struct{}), done: make(chan struct{})}
	go t.run(cmd, input, s, &diagnostics, r, interval, limit)
	return t, nil
}

type limitedErrors struct{ data []byte }

func (b *limitedErrors) Write(p []byte) (int, error) {
	b.data = append(b.data, p[:min(len(p), 4096-len(b.data))]...)
	return len(p), nil
}

func (b *limitedErrors) policyDenied() bool {
	return bytes.Contains(b.data, []byte("PSSecurityException")) || bytes.Contains(b.data, []byte("ExecutionPolicy")) ||
		bytes.Contains(b.data, []byte("AuthorizationManager")) && bytes.Contains(b.data, []byte("UnauthorizedAccess"))
}

func (t *Task) run(cmd *exec.Cmd, input io.WriteCloser, s *stage, diag *limitedErrors, r Request, interval, limit time.Duration) {
	defer close(t.done)
	defer s.close()
	defer input.Close()
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()
	err, timedOut := t.pace(wait, input, r.Count, interval, limit)
	t.mu.Lock()
	t.finish(s, diag, r, cmd.ProcessState.ExitCode(), err, timedOut)
	t.mu.Unlock()
}

// Closing stdin is a cooperative request only. Keep the task non-final
// until Wait actually returns, even if the child has stopped responding.
func (t *Task) pace(wait <-chan error, input io.WriteCloser, count int, interval, limit time.Duration) (error, bool) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	stop := t.stop
	permits := 0
	timedOut := false
	for {
		select {
		case err := <-wait:
			return err, timedOut
		case <-timer.C:
			t.mu.Lock()
			if t.status.State == "running" {
				timedOut = true
				t.status.State = "stopping"
				t.status.Reason = "deadline_exceeded"
			}
			t.mu.Unlock()
			tick.Stop()
			input.Close()
		case <-stop:
			stop = nil
			tick.Stop()
			input.Close()
		case <-tick.C:
			t.mu.Lock()
			if t.status.State == "running" {
				// At most 30 fixed 3-byte permits. No user text on stdin.
				_, e := io.WriteString(input, "1\r\n")
				permits++
				if e != nil || permits == count {
					tick.Stop()
				}
			}
			t.mu.Unlock()
		}
	}
}

func (t *Task) finish(s *stage, diag *limitedErrors, r Request, code int, err error, timedOut bool) {
	status := Status{PID: t.status.PID, Code: &code}
	switch {
	case code == 0 && err == nil:
		if sum := s.verify(r.Count); sum != "" {
			status.State, status.Rows, status.Result, status.SHA256 = "succeeded", r.Count, r.Name+".txt", sum
		} else {
			status.State, status.Reason = "failed", "invalid_report"
		}
	case diag.policyDenied():
		status.State, status.Reason = "failed", "policy_denied"
	case code == 20 && timedOut:
		status.State, status.Reason = "timed_out", "deadline_exceeded"
	case code == 20 && t.status.State == "stopping":
		status.State = "stopped"
	default:
		status.State, status.Reason = "failed", "process_error"
	}
	t.status = status
}
