package rdpdesktop

// This adapter owns the entire form. No desktop lookup, caller-supplied HWND,
// text, coordinates or synthetic input is supported.
import (
	"fmt"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const formWake = 0x8000 + 114

type formCall struct {
	method string
	live   func() bool
	reply  chan string
}
type TestForm struct {
	thread   uintptr
	requests chan formCall
	done     chan struct{}
}

var formProc = windows.NewCallback(defaultProc)

func OpenTestForm(live func() bool) (*TestForm, string) {
	f := &TestForm{requests: make(chan formCall, 1), done: make(chan struct{})}
	ready := make(chan bool, 1)
	go f.run(live, ready)
	select {
	case ok := <-ready:
		if ok {
			return f, ""
		}
		return nil, "form_unavailable"
	case <-time.After(5 * time.Second):
		go func() {
			if <-ready {
				f.Close()
			}
		}()
		return nil, "outcome_unknown"
	}
}

func (f *TestForm) Closed() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}
func (f *TestForm) Close() {
	if !f.Closed() {
		user.NewProc("PostThreadMessageW").Call(f.thread, formWake+1, 0, 0)
	}
}

func (f *TestForm) Apply(method string, live func() bool) string {
	if f.Closed() {
		return "launch_unavailable"
	}
	expires := time.Now().Add(4 * time.Second)
	q := formCall{method, func() bool { return time.Now().Before(expires) && live() }, make(chan string, 1)}
	select {
	case f.requests <- q:
	default:
		return "form_busy"
	}
	if ok, _, _ := user.NewProc("PostThreadMessageW").Call(f.thread, formWake, 0, 0); ok == 0 {
		select {
		case <-f.requests:
			return "form_unavailable"
		default:
			return "outcome_unknown"
		}
	}
	select {
	case result := <-q.reply:
		return result
	case <-f.done:
		return "outcome_unknown"
	case <-time.After(5 * time.Second):
		return "outcome_unknown"
	}
}

type sampleControls struct {
	root, choice, note, count uintptr
	thread                    uint32
	changes                   int
}

func (f *TestForm) run(live func() bool, ready chan<- bool) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(f.done)
	started := false
	defer func() {
		if !started {
			ready <- false
		}
	}()
	var inst windows.Handle
	if windows.GetModuleHandleEx(windows.GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT, nil, &inst) != nil || !live() {
		return
	}
	cursor, _, _ := loadCursor.Call(0, 32512)
	cls := windowClass{proc: formProc, instance: uintptr(inst), name: wide("ToolkitRDPTestForm"), cursor: cursor, background: 6}
	if atom, _, _ := registerClass.Call(uintptr(unsafe.Pointer(&cls))); atom == 0 {
		return
	}
	defer unregisterClass.Call(uintptr(unsafe.Pointer(cls.name)), cls.instance)
	h, _, _ := createWindow.Call(0, uintptr(unsafe.Pointer(cls.name)), uintptr(unsafe.Pointer(wide("Toolkit RDP · Тестовая форма"))), 0x00c80000, 100, 120, 490, 245, 0, 0, cls.instance, 0)
	if h == 0 {
		return
	}
	f.thread = uintptr(windows.GetCurrentThreadId())
	defer destroyWindow.Call(h)
	font, _, _ := stockObject.Call(17)
	child := func(class, caption string, id, style, x, y, w, height uintptr) uintptr {
		v, _, _ := createWindow.Call(0, uintptr(unsafe.Pointer(wide(class))), uintptr(unsafe.Pointer(wide(caption))), 0x50000000|style, x, y, w, height, h, id, cls.instance, 0)
		if v != 0 {
			sendMessage.Call(v, 0x30, font, 1)
		}
		return v
	}
	if child("STATIC", "Изолированный стенд. Данные не сохраняются.", 10, 0, 20, 14, 440, 25) == 0 ||
		child("STATIC", "Пункт списка", 11, 0, 20, 55, 120, 25) == 0 ||
		child("STATIC", "Образец", 12, 0, 20, 98, 120, 25) == 0 {
		return
	}
	c := sampleControls{root: h, thread: windows.GetCurrentThreadId()}
	c.choice = child("COMBOBOX", "", 101, 3, 150, 50, 285, 120)
	c.note = child("EDIT", "", 102, 0x00800800, 150, 92, 285, 27) // read-only sample, never a password
	c.count = child("STATIC", "Проверено изменений: 0", 103, 0, 20, 150, 432, 35)
	if c.choice == 0 || c.note == 0 || c.count == 0 {
		return
	}
	for i, s := range []string{"Первый", "Второй"} {
		if n, _, _ := sendMessage.Call(c.choice, 0x143, 0, uintptr(unsafe.Pointer(wide(s)))); n != uintptr(i) {
			return
		}
	}
	if n, _, _ := sendMessage.Call(c.choice, 0x14e, 0, 0); n != 0 || !live() {
		return
	}
	showWindow.Call(h, 5)
	if !windows.IsWindowVisible(windows.HWND(h)) {
		return
	}
	started = true
	ready <- true
	var m message
	for {
		ok, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ok) <= 0 {
			return
		}
		if m.window == h && m.id == wmClose {
			return
		}
		if m.window == 0 && m.id == formWake+1 {
			return
		}
		if m.window == 0 && m.id == formWake {
			select {
			case q := <-f.requests:
				q.reply <- c.apply(q)
			default:
			}
			continue
		}
		translateMessage.Call(uintptr(unsafe.Pointer(&m)))
		dispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
		if ok, _, _ := user.NewProc("IsWindow").Call(h); ok == 0 {
			return
		}
	}
}

func (c *sampleControls) check(live func() bool) string {
	if !live() {
		return "user_required"
	}
	top, _, _ := user.NewProc("GetForegroundWindow").Call()
	if top == 0 {
		return "foreground_unavailable"
	}
	if top != c.root {
		return "form_inactive"
	}
	if !c.validControls() {
		return "user_required"
	}
	return ""
}

func (c *sampleControls) validControls() bool {
	popup, _, _ := user.NewProc("GetLastActivePopup").Call(c.root)
	if popup != c.root || windows.GetCurrentThreadId() != c.thread {
		return false
	}
	for _, h := range []uintptr{c.root, c.choice, c.note, c.count} {
		var pid uint32
		tid, e := windows.GetWindowThreadProcessId(windows.HWND(h), &pid)
		enabled, _, _ := user.NewProc("IsWindowEnabled").Call(h)
		if e != nil || tid != c.thread || pid != windows.GetCurrentProcessId() || enabled == 0 || !windows.IsWindowVisible(windows.HWND(h)) {
			return false
		}
	}
	// Reject duplicate or replaced direct children even if GetDlgItem would
	// still return the original. Only this thread creates or destroys controls.
	found := 0
	for h, _, _ := user.NewProc("GetWindow").Call(c.root, 5); h != 0; h, _, _ = user.NewProc("GetWindow").Call(h, 2) {
		id, _, _ := user.NewProc("GetDlgCtrlID").Call(h)
		if id == 101 && h == c.choice || id == 102 && h == c.note {
			found++
		} else if id == 101 || id == 102 {
			return false
		}
	}
	style, _, _ := user.NewProc("GetWindowLongW").Call(c.note, ^uintptr(15))
	masked, _, _ := sendMessage.Call(c.note, 0xd2, 0, 0)
	dropped, _, _ := sendMessage.Call(c.choice, 0x157, 0, 0)
	return found == 2 && style&0x820 == 0x800 && masked == 0 && dropped == 0
}
func (c *sampleControls) apply(q formCall) string {
	if why := c.check(q.live); why != "" {
		return why
	}
	selected := func() uintptr { n, _, _ := sendMessage.Call(c.choice, 0x147, 0, 0); return n }
	const sample = "TEST-114"
	switch q.method {
	case "select_test_item":
		n, _, _ := sendMessage.Call(c.choice, 0x146, 0, 0)
		if n != 2 || selected() != 0 {
			return "context_changed"
		}
		if why := c.check(q.live); why != "" {
			return why
		}
		if index, _, _ := sendMessage.Call(c.choice, 0x14e, 1, 0); index != 1 || selected() != 1 {
			return "outcome_unknown"
		}
	case "fill_test_field":
		if n, _, _ := sendMessage.Call(c.note, 0xe, 0, 0); n != 0 {
			return "context_changed"
		}
		if why := c.check(q.live); why != "" {
			return why
		}
		if ok, _, _ := setWindowText.Call(c.note, uintptr(unsafe.Pointer(wide(sample)))); ok == 0 {
			return "outcome_unknown"
		}
		var buf [16]uint16
		sendMessage.Call(c.note, 0xd, uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])))
		if windows.UTF16ToString(buf[:]) != sample {
			return "outcome_unknown"
		}
	default:
		return "user_required"
	}
	if c.check(q.live) != "" {
		return "outcome_unknown"
	}
	c.changes++
	label := fmt.Sprintf("Проверено изменений: %d", c.changes)
	setWindowText.Call(c.count, uintptr(unsafe.Pointer(wide(label))))
	return ""
}
