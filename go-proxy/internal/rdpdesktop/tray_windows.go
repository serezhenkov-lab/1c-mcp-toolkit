package rdpdesktop

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"toolkit-proxy/internal/rdpenv"
)

type Event int

const (
	Ready Event = iota + 1
	Disconnected
	Reconnected
	Pause
	Resume
	Revoke
	Review
	Exit
	details
)

var ErrAlreadyRunning = errors.New("агент Toolkit уже запущен в этом сеансе Windows")

// Local is the kernel namespace of this Windows session, not the machine.
// The existence of the handle is the lock. There is no thread ownership.
func acquireInstance(name string) (windows.Handle, error) {
	h, err := windows.CreateMutex(nil, false, wide(`Local\`+name))
	if err == windows.ERROR_ALREADY_EXISTS {
		windows.CloseHandle(h)
		return 0, ErrAlreadyRunning
	}
	return h, err
}

type controls struct {
	session                  uint32
	generation               uint64
	emit                     func(Event)
	paused, revoked, stopped bool
}

func (c *controls) sessionChange(reason, session uintptr) {
	if session != uintptr(c.session) {
		return
	}
	switch reason {
	case windows.WTS_REMOTE_DISCONNECT, windows.WTS_CONSOLE_DISCONNECT:
		c.send(Disconnected)
	case windows.WTS_REMOTE_CONNECT, windows.WTS_CONSOLE_CONNECT:
		c.send(Reconnected)
	case windows.WTS_SESSION_LOGOFF:
		c.send(Exit)
	}
}

func (c *controls) send(e Event) {
	if c.stopped || c.revoked && e != Exit && e != Review {
		return
	}
	switch e {
	case Reconnected, Disconnected:
		c.generation++
	case Pause, Resume:
		c.paused = e == Pause
	case Revoke:
		c.revoked = true
	case Exit:
		c.stopped = true
	}
	c.emit(e)
}

type item struct {
	id   Event
	text string
}

func (c *controls) items() []item {
	items := []item{{details, "Сведения"}}
	if c.revoked {
		return append(items, item{Exit, "Выход"})
	}
	items = append(items, item{Review, "Сверить операцию…"})
	toggle := item{Pause, "Пауза"}
	if c.paused {
		toggle = item{Resume, "Возобновить"}
	}
	return append(items, toggle, item{Revoke, "Отозвать доверие"}, item{Exit, "Выход"})
}

// The details window is modeless so the menu, cancellation and session
// notifications stay available while the user is reading the status.
type tray struct {
	controls
	ctx                          context.Context
	status                       func() string
	reviews                      func() ([]ReviewChoice, error)
	notice                       string
	window, edit, taskbarCreated uintptr
	normalIcon, pauseIcon        uintptr
	notify                       notifyIconData
	lastText                     string
	inMenu                       bool
	err                          error
}

var (
	active     atomic.Pointer[tray]
	windowProc = windows.NewCallback(dispatch)
)

// Run blocks until Exit or cancellation. Callbacks run on the window thread
// and must be short. The first status line is the tooltip. Only return text
// suitable for display locally, with no credentials or other sensitive data.
func Run(ctx context.Context, onEvent func(Event), status func() string) error {
	return RunWithReview(ctx, onEvent, status, nil)
}

// RunWithReview offers a local review action separate from the remote protocol.
func RunWithReview(ctx context.Context, onEvent func(Event), status func() string, reviews func() ([]ReviewChoice, error)) error {
	return RunWithDetails(ctx, onEvent, status, reviews, false)
}

func RunWithDetails(ctx context.Context, onEvent func(Event), status func() string, reviews func() ([]ReviewChoice, error), show bool) error {
	if ctx.Err() != nil {
		return nil
	}
	lock, err := acquireInstance("1C.MCP.Toolkit.RDPSessionAgent" + rdpenv.Suffix)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(lock)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	t := &tray{ctx: ctx, status: status, reviews: reviews, controls: controls{emit: onEvent}}
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &t.session); err != nil {
		return err
	}
	if t.session == 0 {
		return errors.New("для агента нужен интерактивный сеанс Windows")
	}
	var instance windows.Handle
	if err := windows.GetModuleHandleEx(windows.GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT, nil, &instance); err != nil {
		return err
	}
	t.normalIcon = createTrayIcon(false)
	if t.normalIcon != 0 {
		defer destroyIcon.Call(t.normalIcon)
	} else {
		t.normalIcon, _, err = loadIcon.Call(0, 32512) // shared IDI_APPLICATION
		if t.normalIcon == 0 {
			return os.NewSyscallError("LoadIconW", err)
		}
	}
	t.pauseIcon = createTrayIcon(true)
	if t.pauseIcon != 0 {
		defer destroyIcon.Call(t.pauseIcon)
	} else {
		t.pauseIcon = t.normalIcon
	}
	cursor, _, _ := loadCursor.Call(0, 32512) // shared IDC_ARROW
	c := windowClass{
		proc: windowProc, instance: uintptr(instance), name: wide("ToolkitRDPSessionAgent"),
		icon: t.normalIcon, cursor: cursor, background: 6, // COLOR_WINDOW + 1
	}
	if atom, _, e := registerClass.Call(uintptr(unsafe.Pointer(&c))); atom == 0 {
		return os.NewSyscallError("RegisterClassW", e)
	}
	defer unregisterClass.Call(uintptr(unsafe.Pointer(c.name)), c.instance)
	const (
		overlappedWindow = 0x00cf0000
		useDefault       = 0x80000000
	)
	t.window, _, err = createWindow.Call(0, uintptr(unsafe.Pointer(c.name)), uintptr(unsafe.Pointer(wide("Toolkit — агент сеанса RDP"))),
		overlappedWindow, useDefault, useDefault, 640, 380, 0, 0, c.instance, 0)
	if t.window == 0 {
		return os.NewSyscallError("CreateWindowExW", err)
	}
	defer destroyWindow.Call(t.window)
	const editStyle = 0x50000000 | 0x00200000 | 0x0004 | 0x0800 // CHILD|VISIBLE|VSCROLL|MULTILINE|READONLY
	t.edit, _, err = createWindow.Call(0, uintptr(unsafe.Pointer(wide("EDIT"))), 0, editStyle, 0, 0, 0, 0, t.window, 0, c.instance, 0)
	if t.edit == 0 {
		return os.NewSyscallError("CreateWindowExW(EDIT)", err)
	}
	font, _, _ := stockObject.Call(17)        // DEFAULT_GUI_FONT
	sendMessage.Call(t.edit, 0x0030, font, 1) // WM_SETFONT
	t.resize()
	t.taskbarCreated, _, err = registerMessage.Call(uintptr(unsafe.Pointer(wide("TaskbarCreated"))))
	if t.taskbarCreated == 0 {
		return os.NewSyscallError("RegisterWindowMessageW", err)
	}
	if ok, _, e := registerSession.Call(t.window, 0); ok == 0 { // NOTIFY_FOR_THIS_SESSION
		return os.NewSyscallError("WTSRegisterSessionNotification", e)
	}
	defer unregisterSession.Call(t.window)
	timer, _, err := setTimer.Call(t.window, 1, 1000, 0)
	if timer == 0 {
		return os.NewSyscallError("SetTimer", err)
	}
	defer killTimer.Call(t.window, timer)

	t.notify = notifyIconData{
		size: uint32(unsafe.Sizeof(t.notify)), window: t.window, id: 1,
		flags:    1 | 2 | 4 | 0x80, // NIF_MESSAGE|NIF_ICON|NIF_TIP|NIF_SHOWTIP
		callback: wmTray, version: 4,
	}
	if !t.refresh(true) {
		return errIcon
	}
	defer t.shell(nimDelete)
	if ctx.Err() != nil {
		return nil
	}
	active.Store(t)
	defer active.Store(nil)
	t.send(Ready)
	if show {
		showWindow.Call(t.window, windows.SW_SHOWNORMAL)
	}
	defer t.send(Exit)
	var m message
	for !t.stopped && ctx.Err() == nil {
		n, _, e := getMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(n) == -1 {
			return os.NewSyscallError("GetMessageW", e)
		}
		if n == 0 {
			break
		}
		translateMessage.Call(uintptr(unsafe.Pointer(&m)))
		dispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
	return t.err
}

func (t *tray) resize() {
	var r windows.Rect
	getClientRect.Call(t.window, uintptr(unsafe.Pointer(&r)))
	moveWindow.Call(t.edit, 10, 10, uintptr(max(0, r.Right-20)), uintptr(max(0, r.Bottom-20)), 1)
}

func (t *tray) shell(action uintptr) bool {
	ok, _, _ := notifyIcon.Call(action, uintptr(unsafe.Pointer(&t.notify)))
	return ok != 0
}

var errIcon = errors.New("не удалось показать значок агента Toolkit в области уведомлений")

func (t *tray) refresh(add bool) bool {
	raw := t.status()
	if t.notice != "" {
		summary, detail, _ := strings.Cut(raw, "\n")
		raw = summary + "\n" + t.notice + "\n\n" + detail
	}
	text, tip := displayText(raw)
	if t.lastText != text {
		setWindowText.Call(t.edit, uintptr(unsafe.Pointer(wide(text))))
		t.lastText = text
	}
	icon := t.normalIcon
	if t.paused || t.revoked {
		icon = t.pauseIcon
	}
	if !add && t.notify.tip == tip && t.notify.icon == icon {
		return true
	}
	t.notify.tip, t.notify.icon = tip, icon
	if !add && t.shell(nimModify) {
		return true
	}
	if !t.shell(nimAdd) {
		// Explorer also sends TaskbarCreated after a DPI change.
		return t.shell(nimModify)
	}
	if t.shell(nimSetVersion) {
		return true
	}
	t.shell(nimDelete)
	return false
}

func displayText(s string) (string, [128]uint16) {
	s = strings.ReplaceAll(s, "\x00", "�")
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	first, _, _ := strings.Cut(s, "\n")
	var tip [128]uint16
	copy(tip[:], utf16.Encode([]rune(limited(first, 110))))
	return limited(strings.ReplaceAll(s, "\n", "\r\n"), 2048), tip
}

func limited(s string, size int) string {
	u := utf16.Encode([]rune(s))
	if len(u) <= size {
		return s
	}
	n := size - 1
	if utf16.IsSurrogate(rune(u[n-1])) && u[n-1] < 0xdc00 {
		n--
	}
	return string(utf16.Decode(u[:n])) + "…"
}

func (t *tray) popup(items []item) Event {
	h, _, _ := createMenu.Call()
	if h == 0 {
		return 0
	}
	defer destroyMenu.Call(h)
	for _, i := range items {
		if ok, _, _ := appendMenu.Call(h, 0, uintptr(i.id), uintptr(unsafe.Pointer(wide(i.text)))); ok == 0 {
			return 0
		}
	}
	var p point
	getCursor.Call(uintptr(unsafe.Pointer(&p)))
	foreground.Call(t.window)
	// Only act on a command returned by this menu, never a stray WM_COMMAND.
	id, _, _ := trackMenu.Call(h, 0x0100|0x0080|2, uintptr(p.x), uintptr(p.y), 0, t.window, 0)
	postMessage.Call(t.window, 0, 0, 0) // WM_NULL, let Explorer dismiss the menu
	if t.stopped || t.ctx.Err() != nil {
		return 0
	}
	for _, i := range items {
		if id != uintptr(i.id) {
			continue
		}
		return i.id
	}
	return 0
}

func (t *tray) menu() {
	if t.inMenu {
		return
	}
	t.inMenu = true
	defer func() { t.inMenu = false }()
	id := t.popup(t.items())
	if id == 0 {
		return
	}
	t.notice = ""
	if id == Review && t.reviews != nil {
		t.notice = t.review(t.popup, func(prompt string) bool {
			answer, err := windows.MessageBox(windows.HWND(t.window), wide(prompt), wide("Toolkit — ручная сверка"),
				windows.MB_YESNO|windows.MB_ICONWARNING|windows.MB_DEFBUTTON2)
			return err == nil && answer == 6 // IDYES, default is No
		})
	}
	if t.stopped || t.ctx.Err() != nil {
		return
	}
	if id != details {
		t.send(id)
	}
	if id == details || id == Review {
		showWindow.Call(t.window, windows.SW_RESTORE)
		foreground.Call(t.window)
	}
}

func dispatch(hwnd, msg, w, l uintptr) uintptr {
	t := active.Load()
	if t != nil && t.window == hwnd && !t.stopped {
		switch msg {
		case wmClose:
			showWindow.Call(hwnd, windows.SW_HIDE)
			return 0
		case wmSize:
			t.resize()
			return 0
		case wmEndSession:
			if w != 0 {
				t.send(Exit)
			}
		case wmSessionChange:
			t.sessionChange(w, l)
		case wmTray:
			switch l & 0xffff {
			case 0x007b, 0x0400, 0x0401: // WM_CONTEXTMENU, NIN_SELECT, NIN_KEYSELECT
				t.menu()
			default:
				return 0
			}
		case wmTimer, t.taskbarCreated:
			// Refresh or restore after Explorer restarts.
		default:
			return defaultProc(hwnd, msg, w, l)
		}
		if t.ctx.Err() != nil {
			t.send(Exit)
		}
		if !t.stopped && !t.refresh(msg == t.taskbarCreated) {
			// Never keep running without a user-visible control.
			t.err = errIcon
			t.send(Exit)
		}
		if t.stopped && t.inMenu {
			endMenu.Call()
		}
		return 0
	}
	return defaultProc(hwnd, msg, w, l)
}
