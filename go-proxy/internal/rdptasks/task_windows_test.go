package rdptasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func wait(t *testing.T, task *Task) Status {
	t.Helper()
	select {
	case <-task.Done():
		return task.Status()
	case <-time.After(12 * time.Second):
		t.Fatal("demo process is still running", task.Status())
	}
	return Status{}
}

func TestDemo(t *testing.T) {
	for _, name := range []string{"demo_bat", "demo_powershell"} {
		t.Run(name, func(t *testing.T) {
			r := Request{Name: name, Count: 3}
			task, e := start(t.Context(), r, 150*time.Millisecond, 9*time.Second, nil)
			if e == ErrPolicy {
				t.Skip("interpreter blocked by policy")
			}
			if e != nil {
				t.Fatal(e)
			}
			s := wait(t, task)
			if s.Reason == "policy_denied" {
				t.Skip("script blocked by policy")
			}
			want := fmt.Sprintf("%x", sha256.Sum256([]byte("row 1\r\nrow 2\r\nrow 3\r\n")))
			if s.State != "succeeded" || s.Code == nil || *s.Code != 0 || s.Rows != 3 || s.SHA256 != want || s.Result != name+".txt" || s.PID == 0 {
				t.Fatal(s)
			}
			*s.Code = -1
			if *task.Status().Code != 0 || task.Stop() != ErrDenied {
				t.Fatal("reused completed process")
			}
			for _, reason := range []string{"stopped", "timed_out"} {
				deadline := 10 * time.Second
				if reason == "timed_out" {
					deadline = 100 * time.Millisecond
				}
				task, e := start(t.Context(), r, 5*time.Second, deadline, nil)
				if e != nil {
					t.Fatal(e)
				}
				if reason == "stopped" && (task.Stop() != nil || task.Stop() != ErrDenied) {
					t.Fatal("stop")
				}
				s := wait(t, task)
				if s.State != reason || s.Code == nil || *s.Code != 20 || s.SHA256 != "" || s.Result != "" {
					t.Fatal(reason, s)
				}
			}
		})
	}
}

func TestValidation(t *testing.T) {
	for _, r := range []Request{{"demo_bat", 0}, {"demo_powershell", 31}, {"demo_bat & echo x", 1}, {"demo.ps1", 1}, {"other", 3}} {
		if task, e := Start(t.Context(), r); task != nil || e != ErrDenied {
			t.Fatal("invalid request accepted")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if task, e := Start(ctx, Request{"demo_bat", 1}); task != nil || e != context.Canceled {
		t.Fatal("cancelled request accepted")
	}
	if task, e := StartChecked(t.Context(), Request{"demo_bat", 1}, func() bool { return false }); task != nil || e != ErrDenied {
		t.Fatal("revoked request accepted")
	}
}

func TestSimulatedInputWait(t *testing.T) {
	task := &Task{status: Status{State: "running"}, stop: make(chan struct{}), done: make(chan struct{})}
	reader, input := io.Pipe()
	defer reader.Close()
	exit := make(chan error, 1)
	go func() {
		defer close(task.done)
		err, timedOut := task.pace(exit, input, 1, time.Hour, 10*time.Millisecond)
		task.mu.Lock()
		defer task.mu.Unlock()
		task.finish(nil, &limitedErrors{}, Request{}, 20, err, timedOut)
	}()
	// No interpreter or UI: model a child that waits for input and delays exit.
	if _, e := reader.Read(make([]byte, 1)); e != io.EOF {
		t.Fatal("no cooperative deadline")
	}
	s := task.Status()
	if s.State != "stopping" || s.Reason != "deadline_exceeded" || s.Code != nil || task.Stop() == nil {
		t.Fatal("reported a premature exit")
	}
	exit <- errors.New("mock exit")
	if got := wait(t, task); got.State != "timed_out" || got.Code == nil || *got.Code != 20 {
		t.Fatal(got)
	}
}

func TestIndependentJobs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	first, e := Start(ctx, Request{"demo_bat", 30})
	if e != nil {
		cancel()
		t.Fatal(e)
	}
	defer first.Stop()
	second, e := Start(ctx, Request{"demo_bat", 1})
	cancel()
	if e != nil {
		t.Fatal(e)
	}
	defer second.Stop()
	if first.Status().PID == second.Status().PID || first.Stop() != nil {
		t.Fatal("wrong owner")
	}
	if got := wait(t, first); got.State != "stopped" {
		t.Fatal(got)
	}
	if got := wait(t, second); got.State != "succeeded" || got.Rows != 1 {
		t.Fatal(got)
	}
}

func TestStagingShortTemp(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "Toolkit temporary directory")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	ptr, err := windows.UTF16PtrFromString(parent)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, 32768)
	n, err := windows.GetShortPathName(ptr, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		t.Fatal("cannot read temporary directory alias", err)
	}
	short := windows.UTF16ToString(buf[:n])
	if strings.EqualFold(parent, short) {
		t.Skip("no 8.3 alias on this volume")
	}
	t.Setenv("TMP", short)
	t.Setenv("TEMP", short)
	if !strings.EqualFold(os.TempDir(), short) {
		t.Fatal("unexpected temporary directory")
	}
	s, err := prepare("demo.bat", batch)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	a, err := os.Stat(parent)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(filepath.Dir(s.dir))
	if err != nil || !os.SameFile(a, b) {
		t.Fatal("staging parent changed")
	}
}

func TestStagingRejectsRedirect(t *testing.T) {
	root := t.TempDir()
	s := &stage{}
	defer s.close()
	for _, path := range []string{"relative", filepath.Join(root, "absent"), `\\server\share\temp`} {
		if _, err := s.stagingParent(path); err != ErrStage {
			t.Fatal("unsafe temporary directory accepted")
		}
	}
	targetDir := filepath.Join(root, "destination")
	if err := os.MkdirAll(filepath.Join(targetDir, "inside"), 0700); err != nil {
		t.Fatal(err)
	}
	// A temporary junction works without the symbolic-link privilege.
	link := filepath.Join(root, "link")
	if err := os.Mkdir(link, 0700); err != nil {
		t.Fatal(err)
	}
	p, _ := windows.UTF16PtrFromString(link)
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatal(err)
	}
	target, _ := windows.UTF16FromString("\\??\\" + targetDir)
	n := uint16(len(target) * 2)
	var data bytes.Buffer
	for _, v := range []any{uint32(windows.IO_REPARSE_TAG_MOUNT_POINT), n + 10, uint16(0), uint16(0), n - 2, n, uint16(0), target, uint16(0)} {
		if err := binary.Write(&data, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	var ret uint32
	err = windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &data.Bytes()[0], uint32(data.Len()), nil, 0, &ret, nil)
	windows.CloseHandle(h)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, filepath.Join(link, "inside")} {
		if _, err := s.stagingParent(path); err != ErrStage {
			t.Fatal("redirected temporary directory accepted")
		}
	}
}

func TestStaging(t *testing.T) {
	path := filepath.Join(t.TempDir(), "other.bat")
	if err := os.WriteFile(path, append([]byte("rem changed\r\n"), batch...), 0600); err != nil {
		t.Fatal(err)
	}
	if f, err := pin(path, batch); f != nil || err != ErrStage {
		t.Fatal("changed script accepted")
	}
	s, err := prepare("demo.bat", batch)
	if err != nil {
		t.Fatal(err)
	}
	if f, e := os.OpenFile(filepath.Join(s.dir, "demo.bat"), os.O_WRONLY, 0); e == nil {
		f.Close()
		t.Fatal("script is mutable")
	}
	if _, e := s.report.WriteString("row 2\r\n"); e != nil {
		t.Fatal(e)
	}
	task := &Task{}
	task.finish(s, &limitedErrors{}, Request{Name: "demo_bat", Count: 1}, 0, nil, false)
	if task.Status().Reason != "invalid_report" {
		t.Fatal("invalid report accepted")
	}
	s.close()
	if _, err := os.Stat(s.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staging directory retained")
	}
}

func TestPolicyDiagnostic(t *testing.T) {
	var diag limitedErrors
	diag.Write([]byte("private details PSSecurityException /P sample"))
	diag.Write(make([]byte, 8192))
	task := &Task{}
	task.finish(nil, &diag, Request{Name: "demo_powershell", Count: 1}, 1, errors.New("private details"), false)
	s := task.Status()
	b, _ := json.Marshal(s)
	if s.State != "failed" || s.Reason != "policy_denied" || strings.Contains(string(b), "private") || strings.Contains(string(b), "sample") || len(diag.data) > 4096 {
		t.Fatal("unsafe diagnostic")
	}
}
