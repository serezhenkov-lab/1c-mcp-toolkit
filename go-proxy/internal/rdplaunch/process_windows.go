package rdplaunch

import (
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

type Status struct {
	Debug    string  `json:"dbgs,omitempty"`
	PID      uint32  `json:"pid"`
	State    string  `json:"state"`
	ExitCode *uint32 `json:"exit_code,omitempty"`
	Window   bool    `json:"window"`
	Dialog   bool    `json:"dialog"`
}

// A Process is never reconstructed from a PID. CreateProcess runs as the
// agent's user, on the same desktop, without inheriting agent handles.
type Process struct {
	mu       sync.Mutex
	debug    *debugSession
	debugEnd string
	handle   windows.Handle
	pid      uint32
	created  windows.Filetime
	files    heldFiles
}

func spawn(exe string, args []string) (*Process, error) {
	return spawnInJob(exe, args, 0)
}

func spawnInJob(exe string, args []string, job windows.Handle) (*Process, error) {
	app, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return nil, ErrStart
	}
	dir, err := windows.UTF16PtrFromString(filepath.Dir(exe))
	if err != nil {
		return nil, ErrStart
	}
	line, err := windows.UTF16FromString(windows.ComposeCommandLine(append([]string{exe}, args...)))
	if err != nil {
		return nil, ErrStart
	}
	defer clear(line)
	if len(line) > 32767 {
		return nil, ErrStart
	}
	var info windows.ProcessInformation
	var setup windows.StartupInfoEx
	var flags uint32
	setup.Cb = uint32(unsafe.Sizeof(setup.StartupInfo))
	if job != 0 {
		// WinBase.h PROC_THREAD_ATTRIBUTE_JOB_LIST. Assign atomically.
		const attributeJobList = 0x2000d
		list, e := windows.NewProcThreadAttributeList(1)
		if e != nil {
			return nil, ErrStart
		}
		defer list.Delete()
		if list.Update(attributeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)) != nil {
			return nil, ErrStart
		}
		setup.ProcThreadAttributeList = list.List()
		setup.Cb = uint32(unsafe.Sizeof(setup))
		flags = windows.EXTENDED_STARTUPINFO_PRESENT
	}
	if windows.CreateProcess(app, &line[0], nil, nil, false, flags, nil, dir, &setup.StartupInfo, &info) != nil {
		return nil, ErrStart
	}
	windows.CloseHandle(info.Thread)
	p := &Process{handle: info.Process, pid: info.ProcessId}
	p.created = creationTime(p.handle)
	// After successful creation never report an error that could invite a
	// second launch. A failed identity observation yields state "unknown".
	return p, nil
}

func creationTime(h windows.Handle) windows.Filetime {
	var created, ended, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &created, &ended, &kernel, &user) != nil {
		return windows.Filetime{}
	}
	return created
}

type windowCheck struct {
	pid             uint32
	visible, dialog bool
}

var (
	user32        = windows.NewLazySystemDLL("user32.dll")
	getWindow     = user32.NewProc("GetWindow")
	isEnabled     = user32.NewProc("IsWindowEnabled")
	getWindowText = user32.NewProc("GetWindowTextW")
	getWindowLong = user32.NewProc("GetWindowLongW")
)

// An active standard dialog or a custom popup with a disabled owner is
// evidence of a dialog, not proof of what input, if any, is required.
func looksLikeDialog(active bool, class string, disabledOwner bool) bool {
	return active && (class == "#32770" || disabledOwner)
}

// 1C 8.5 can show an owned login popup without disabling its owner. Match
// only the fixed product caption, never inspect controls or expose text.
func loginPopupCandidate(class string, style uint32) bool {
	const popup, child, titleBar = 0x80000000, 0x40000000, 0x00c00000
	suffix, ok := strings.CutPrefix(class, "V8Window0.")
	if !ok || style&(popup|child|titleBar) != popup {
		return false
	}
	id, err := strconv.ParseUint(suffix, 16, 64)
	return err == nil && id != 0
}

func loginCaption(caption string) bool {
	return caption == "1С:Предприятие" || caption == "1C:Enterprise"
}

// Called only for an active top-level window with a same-process owner.
func isLoginPopup(hwnd windows.HWND, class string) bool {
	const gwlStyle = ^uintptr(15) // GWL_STYLE = -16
	style, _, _ := getWindowLong.Call(uintptr(hwnd), gwlStyle)
	if !loginPopupCandidate(class, uint32(style)) {
		return false
	}
	// Both supported captions fit with room for a suffix and the NUL.
	// A longer title must never match by truncation.
	var buf [16]uint16
	n, _, _ := getWindowText.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return n > 0 && n < uintptr(len(buf)-1) && loginCaption(windows.UTF16ToString(buf[:n]))
}

var checkWindow = windows.NewCallback(func(hwnd windows.HWND, w *windowCheck) uintptr {
	var pid uint32
	thread, err := windows.GetWindowThreadProcessId(hwnd, &pid)
	if err != nil || pid != w.pid || !windows.IsWindowVisible(hwnd) || w.dialog {
		return 1
	}
	w.visible = true
	var info windows.GUIThreadInfo
	info.Size = uint32(unsafe.Sizeof(info))
	if windows.GetGUIThreadInfo(thread, &info) != nil || info.Active != hwnd {
		return 1
	}
	var class [256]uint16
	windows.GetClassName(hwnd, &class[0], int32(len(class)))
	name := windows.UTF16ToString(class[:])
	disabledOwner, sameProcessOwner := false, false
	const gwOwner = 4
	if owner, _, _ := getWindow.Call(uintptr(hwnd), gwOwner); owner != 0 {
		if _, e := windows.GetWindowThreadProcessId(windows.HWND(owner), &pid); e == nil && pid == w.pid {
			sameProcessOwner = true
			enabled, _, _ := isEnabled.Call(owner)
			disabledOwner = enabled == 0
		}
	}
	w.dialog = looksLikeDialog(info.Active == hwnd, name, disabledOwner) || sameProcessOwner && isLoginPopup(hwnd, name)
	return 1
})

func visibleWindow(id uint32) (windowCheck, bool) {
	var ours, theirs uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &ours) != nil || ours == 0 ||
		windows.ProcessIdToSessionId(id, &theirs) != nil || ours != theirs {
		return windowCheck{}, false
	}
	w := windowCheck{pid: id}
	err := windows.EnumWindows(checkWindow, unsafe.Pointer(&w))
	return w, err == nil
}

func (p *Process) Status() Status { return p.status(visibleWindow) }

func (p *Process) status(observe func(uint32) (windowCheck, bool)) Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	unknown := Status{State: "unknown"}
	if p.handle == 0 || p.pid == 0 || p.created == (windows.Filetime{}) {
		return unknown
	}
	id, err := windows.GetProcessId(p.handle)
	if err != nil || id != p.pid || creationTime(p.handle) != p.created {
		return unknown
	}
	var w windowCheck
	state, err := windows.WaitForSingleObject(p.handle, 0)
	if err == nil && state == uint32(windows.WAIT_TIMEOUT) {
		var ok bool
		w, ok = observe(id)
		if !ok {
			return unknown
		}
		state, err = windows.WaitForSingleObject(p.handle, 0)
	}
	if err != nil {
		return unknown
	}
	switch state {
	case uint32(windows.WAIT_TIMEOUT):
		st := Status{PID: id, State: "running", Window: w.visible, Dialog: w.visible && w.dialog}
		if p.debug != nil {
			st.Debug = "unverified"
			if p.debug.server.listener(p.debug.port) == listenerOwned {
				st.Debug = "ready"
			}
		}
		return st
	case windows.WAIT_OBJECT_0:
		var code uint32
		if windows.GetExitCodeProcess(p.handle, &code) == nil {
			p.stopDebug()
			p.files.close()
			return Status{PID: id, State: "exited", ExitCode: &code, Debug: p.debugEnd}
		}
	}
	return unknown
}

func (p *Process) stopDebug() {
	if p.debug == nil {
		return
	}
	p.debugEnd = p.debug.close()
	p.debug = nil
}

// Close releases the dedicated debug server and observation handles. It does not send messages to
// windows, terminate a user process or make any assertion about saved data.
func (p *Process) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopDebug()
	p.files.close()
	if p.handle == 0 {
		return nil
	}
	h := p.handle
	p.handle = 0
	return windows.CloseHandle(h)
}
