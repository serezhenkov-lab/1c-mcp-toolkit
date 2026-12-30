package rdplaunch

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows broadcasts Ctrl+C to a whole console. Only a dedicated instance
// of this executable may start and stop dbgs in its own new console. It
// receives no project, login, command line or PID from the transport.
var consoleMembers = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")

func privateConsole(child uint32) bool {
	var ids [3]uint32
	n, _, _ := consoleMembers.Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids)))
	me := windows.GetCurrentProcessId()
	if child == 0 {
		return n == 1 && ids[0] == me
	}
	return n == 2 && me != child && ((ids[0] == me && ids[1] == child) || (ids[1] == me && ids[0] == child))
}

type debugImages struct {
	Client       Artifact
	Registration DebugRegistration
}

type debugIdentity struct {
	PID     uint32
	Created windows.Filetime
}

// RunDebugConsole owns exactly one pinned dbgs. The control pipe carries
// one setup record. Closing the pipe also works if the agent disappears.
func RunDebugConsole() error {
	var images debugImages
	if !privateConsole(0) || json.NewDecoder(io.LimitReader(os.Stdin, 32768)).Decode(&images) != nil {
		return ErrDenied
	}
	d := images.Registration
	var files heldFiles
	defer files.close()
	if d.Port < 1024 || files.debugPair(images.Client, d.Server, d.Version) != nil || loopbackListener(d.Port, 0) != listenerAbsent {
		return ErrDenied
	}
	// A dedicated, unnamed job owns dbgs only, never 1C or the agent.
	// If the console dies or dbgs hangs after releasing its listener,
	// Windows reclaims that single child. This is NOT a graceful success.
	job, e := windows.CreateJobObject(nil, nil)
	if e != nil {
		return ErrStart
	}
	defer windows.CloseHandle(job)
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS
	limits.BasicLimitInformation.ActiveProcessLimit = 1
	if _, e := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); e != nil {
		return ErrStart
	}
	server, e := spawnInJob(d.Server.Path, []string{"--addr=127.0.0.1", "--port=" + strconv.Itoa(int(d.Port))}, job)
	if e != nil {
		return e
	}
	defer server.Close()
	// Install our handler only after CreateProcess. dbgs must handle Ctrl+C itself.
	ignore := windows.NewLazySystemDLL("kernel32.dll").NewProc("SetConsoleCtrlHandler")
	if ok, _, _ := ignore.Call(0, 1); ok == 0 {
		return ErrStart
	}
	if json.NewEncoder(os.Stdout).Encode(debugIdentity{server.pid, server.created}) == nil {
		var b [1]byte
		_, _ = os.Stdin.Read(b[:])
	}
	if !privateConsole(server.pid) || server.status(noWindow).State != "running" || windows.GenerateConsoleCtrlEvent(windows.CTRL_C_EVENT, 0) != nil {
		return ErrDenied
	}
	if event, err := windows.WaitForSingleObject(server.handle, 4000); err != nil || event != windows.WAIT_OBJECT_0 {
		return ErrStart
	}
	st := server.status(noWindow)
	if st.ExitCode == nil || *st.ExitCode != 0 {
		return ErrStart
	}
	return nil
}

func noWindow(uint32) (windowCheck, bool) { return windowCheck{}, true }

type debugSession struct {
	expected debugClient
	exitCode *uint32
	input    io.WriteCloser
	done     chan error
	server   *Process
	port     uint16
}

func (s *debugSession) close() string {
	_ = s.input.Close()
	if s.server != nil {
		defer s.server.Close()
	}
	select {
	case err := <-s.done:
		if s.server == nil {
			return "unverified"
		}
		// The console may exit before Windows signals the last job member.
		windows.WaitForSingleObject(s.server.handle, 1000)
		st := s.server.status(noWindow)
		s.exitCode = st.ExitCode
		state := loopbackListener(s.port, 0)
		if st.ExitCode == nil || state != listenerAbsent {
			return "unverified"
		}
		if err != nil || *st.ExitCode != 0 {
			return "abnormal_exit"
		}
		return "stopped"
	case <-time.After(6 * time.Second):
		return "unverified"
	}
}

func openConsole(images debugImages) (*debugSession, error) {
	exe, e := os.Executable()
	if e != nil {
		return nil, ErrStart
	}
	cmd := exec.Command(exe, "--dbgs-console")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE, HideWindow: true}
	in, e := cmd.StdinPipe()
	if e != nil {
		return nil, ErrStart
	}
	out, e := cmd.StdoutPipe()
	if e != nil {
		in.Close()
		return nil, ErrStart
	}
	if cmd.Start() != nil {
		in.Close()
		out.Close()
		return nil, ErrStart
	}
	s := &debugSession{input: in, done: make(chan error, 1), port: images.Registration.Port}
	reply := make(chan debugIdentity, 1)
	go func() {
		var id debugIdentity
		if json.NewDecoder(io.LimitReader(out, 256)).Decode(&id) != nil {
			id = debugIdentity{}
		}
		reply <- id
		_ = out.Close()
		s.done <- cmd.Wait()
	}()
	var id debugIdentity
	if json.NewEncoder(in).Encode(images) == nil {
		select {
		case id = <-reply:
		case <-time.After(4 * time.Second):
		}
	}
	if id.PID != 0 && id.Created != (windows.Filetime{}) {
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, id.PID)
		if err == nil {
			if creationTime(h) == id.Created {
				s.server = &Process{pid: id.PID, created: id.Created, handle: h}
				return s, nil
			}
			windows.CloseHandle(h)
		}
	}
	s.close()
	return nil, ErrStart
}
