package rdplaunch

import (
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"toolkit-proxy/internal/rdpenv"
)

// The authenticated client adapter arms an editor for one request and advances
// its marker only after reading the entire sample from the active editor.
// Nothing supplied over MCP becomes a character, window handle or key code.
type digitTarget struct {
	root, focus windows.HWND
	thread      uint32
}

func (p *Process) digitTarget(id string) (digitTarget, int) {
	var none digitTarget
	t, why := p.target("window")
	if why != "" {
		return none, -1
	}
	root := uintptr(t.hwnd)
	front, _, _ := user32.NewProc("GetForegroundWindow").Call()
	popup, _, _ := user32.NewProc("GetLastActivePopup").Call(root)
	enabled, _, _ := isEnabled.Call(root)
	var pid uint32
	thread, e := windows.GetWindowThreadProcessId(t.hwnd, &pid)
	if front != root || popup != root || enabled == 0 || e != nil || pid != p.pid || thread == 0 {
		return none, -1
	}
	var info windows.GUIThreadInfo
	info.Size = uint32(unsafe.Sizeof(info))
	if windows.GetGUIThreadInfo(thread, &info) != nil || info.Active != t.hwnd || info.Focus == 0 ||
		info.Capture != 0 || info.MenuOwner != 0 || info.MoveSize != 0 || info.Flags&0x1e != 0 {
		return none, -1
	}
	w := uintptr(info.Focus)
	parent, _, _ := user32.NewProc("GetAncestor").Call(w, 2)
	active, _, _ := isEnabled.Call(w)
	tid, e := windows.GetWindowThreadProcessId(info.Focus, &pid)
	if e != nil || tid != thread || pid != p.pid || parent != root || active == 0 || !windows.IsWindowVisible(info.Focus) {
		return none, -1
	}
	var class [128]uint16
	if _, err := windows.GetClassName(t.hwnd, &class[0], int32(len(class))); err != nil || !strings.HasPrefix(windows.UTF16ToString(class[:]), "V8Window") {
		return none, -1
	}
	for _, key := range []uintptr{0x10, 0x11, 0x12, 0x5b, 0x5c, 1, 2} {
		if down, _, _ := user32.NewProc("GetAsyncKeyState").Call(key); down&0x8000 != 0 {
			return none, -1
		}
	}
	var caption [256]uint16
	n, _, _ := getWindowText.Call(root, uintptr(unsafe.Pointer(&caption[0])), uintptr(len(caption)))
	if n == 0 || n >= uintptr(len(caption)-1) {
		return none, -1
	}
	stage := digitStage(windows.UTF16ToString(caption[:]), id)
	return digitTarget{t.hwnd, info.Focus, thread}, stage
}
func digitStage(caption, id string) int {
	rest, ok := strings.CutPrefix(caption, "Toolkit114-"+id+"-")
	if !ok || len(rest) < 1 || (rest[0] != '0' && rest[0] != '3') {
		return -1
	}
	switch rest[1:] {
	case "", " (1С:Предприятие)", " (1C:Enterprise)":
		return int(rest[0] - '0')
	}
	return -1
}

func (p *Process) TypeTestDigits(id string, live func() bool) string {
	if !rdpenv.Dev || len(id) != 36 || !live() {
		return "user_required"
	}
	return runDigits(func() (digitTarget, int) {
		if !live() {
			return digitTarget{}, -1
		}
		return p.digitTarget(id)
	}, func(dst digitTarget, i int) bool {
		// Address the held process only. Never use global SendInput or activate a window.
		if !live() {
			return false
		}
		now, stage := p.digitTarget(id)
		if now != dst || stage != 0 {
			return false
		}
		vk := uintptr("114"[i])
		scan := uintptr(2)
		if vk == '4' {
			scan = 5
		}
		flags := 1 | (scan << 16)
		post := user32.NewProc("PostMessageW")
		ok, _, _ := post.Call(uintptr(dst.focus), 0x100, vk, flags)
		if ok == 0 {
			return false
		}
		up, _, _ := post.Call(uintptr(dst.focus), 0x101, vk, flags|0xc0000000)
		return up != 0
	}, func() { time.Sleep(70 * time.Millisecond) }, time.Now().Add(10*time.Second))
}

func runDigits(read func() (digitTarget, int), press func(digitTarget, int) bool, wait func(), deadline time.Time) string {
	dst, stage := read()
	if stage != 0 || dst.focus == 0 {
		return "context_changed"
	}
	for i := 0; i < 3; i++ {
		if time.Now().After(deadline) || !press(dst, i) {
			return "outcome_unknown"
		}
	}
	for {
		wait()
		if time.Now().After(deadline) {
			return "outcome_unknown"
		}
		current, ack := read()
		if current != dst || (ack != 0 && ack != 3) {
			return "outcome_unknown"
		}
		if ack == 3 {
			return ""
		}
	}
}
