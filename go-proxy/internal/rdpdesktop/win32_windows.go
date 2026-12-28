package rdpdesktop

import "golang.org/x/sys/windows"

const (
	wmSize          = 0x0005
	wmClose         = 0x0010
	wmEndSession    = 0x0016
	wmTimer         = 0x0113
	wmSessionChange = 0x02b1
	wmTray          = 0x8001 // WM_APP+1
	nimAdd          = 0
	nimModify       = 1
	nimDelete       = 2
	nimSetVersion   = 4
)

// Win32 WNDCLASSW, MSG and NOTIFYICONDATAW use natural pointer alignment.
type windowClass struct {
	style                              uint32
	proc                               uintptr
	classExtra, windowExtra            int32
	instance, icon, cursor, background uintptr
	menu, name                         *uint16
}

type point struct{ x, y int32 }

type message struct {
	window  uintptr
	id      uint32
	w, l    uintptr
	time    uint32
	where   point
	private uint32
}

type notifyIconData struct {
	size                uint32
	window              uintptr
	id, flags, callback uint32
	icon                uintptr
	tip                 [128]uint16
	state, stateMask    uint32
	info                [256]uint16
	version             uint32
	title               [64]uint16
	infoFlags           uint32
	guid                windows.GUID
	balloonIcon         uintptr
}

var (
	user                   = windows.NewLazySystemDLL("user32.dll")
	registerClass          = user.NewProc("RegisterClassW")
	unregisterClass        = user.NewProc("UnregisterClassW")
	createWindow           = user.NewProc("CreateWindowExW")
	destroyWindow          = user.NewProc("DestroyWindow")
	defWindow              = user.NewProc("DefWindowProcW")
	registerMessage        = user.NewProc("RegisterWindowMessageW")
	getMessage             = user.NewProc("GetMessageW")
	postMessage            = user.NewProc("PostMessageW")
	sendMessage            = user.NewProc("SendMessageW")
	translateMessage       = user.NewProc("TranslateMessage")
	dispatchMessage        = user.NewProc("DispatchMessageW")
	setTimer               = user.NewProc("SetTimer")
	killTimer              = user.NewProc("KillTimer")
	getClientRect          = user.NewProc("GetClientRect")
	moveWindow             = user.NewProc("MoveWindow")
	showWindow             = user.NewProc("ShowWindow")
	setWindowText          = user.NewProc("SetWindowTextW")
	loadIcon               = user.NewProc("LoadIconW")
	createIconFromResource = user.NewProc("CreateIconFromResourceEx")
	destroyIcon            = user.NewProc("DestroyIcon")
	loadCursor             = user.NewProc("LoadCursorW")
	getCursor              = user.NewProc("GetCursorPos")
	foreground             = user.NewProc("SetForegroundWindow")
	createMenu             = user.NewProc("CreatePopupMenu")
	appendMenu             = user.NewProc("AppendMenuW")
	trackMenu              = user.NewProc("TrackPopupMenu")
	destroyMenu            = user.NewProc("DestroyMenu")
	endMenu                = user.NewProc("EndMenu")
	stockObject            = windows.NewLazySystemDLL("gdi32.dll").NewProc("GetStockObject")
	notifyIcon             = windows.NewLazySystemDLL("shell32.dll").NewProc("Shell_NotifyIconW")
	registerSession        = wts.NewProc("WTSRegisterSessionNotification")
	unregisterSession      = wts.NewProc("WTSUnRegisterSessionNotification")
)

func wide(s string) *uint16 {
	p, _ := windows.UTF16PtrFromString(s) // literals and sanitized display text only
	return p
}

func defaultProc(hwnd, msg, w, l uintptr) uintptr {
	result, _, _ := defWindow.Call(hwnd, msg, w, l)
	return result
}
