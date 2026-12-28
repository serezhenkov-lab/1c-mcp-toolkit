package rdplaunch

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"toolkit-proxy/internal/rdpshot"
)

var (
	gdi      = windows.NewLazySystemDLL("gdi32.dll")
	wtsQuery = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")
	shotSlot = make(chan struct{}, 1)
)

// Require both an active RDP transport and the ordinary input desktop.
// Never open or switch to a named desktop, including the Winlogon desktop.
func ScreenAvailable() bool {
	var id uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &id) != nil || id == 0 {
		return false
	}
	var state uint32
	var protocol uint16
	var n uint32
	var buf unsafe.Pointer
	for _, key := range []uintptr{8, 16} { // WTSConnectState, WTSClientProtocolType
		ok, _, _ := wtsQuery.Call(0, uintptr(id), key, uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&n)))
		if ok == 0 || buf == nil {
			return false
		}
		if key == 8 && n == 4 {
			state = *(*uint32)(buf)
		} else if key == 16 && n == 2 {
			protocol = *(*uint16)(buf)
		} else {
			windows.WTSFreeMemory(uintptr(buf))
			return false
		}
		windows.WTSFreeMemory(uintptr(buf))
	}
	if state != windows.WTSActive || protocol != 2 {
		return false
	}
	input, _, _ := user32.NewProc("OpenInputDesktop").Call(0, 0, 1) // DESKTOP_READOBJECTS
	if input == 0 {
		return false
	}
	defer user32.NewProc("CloseDesktop").Call(input)
	thread, _, _ := user32.NewProc("GetThreadDesktop").Call(uintptr(windows.GetCurrentThreadId()))
	for _, desktop := range []uintptr{input, thread} {
		var name [48]uint16
		ok, _, _ := user32.NewProc("GetUserObjectInformationW").Call(desktop, 2, uintptr(unsafe.Pointer(&name[0])), unsafe.Sizeof(name), uintptr(unsafe.Pointer(&n)))
		if ok == 0 || windows.UTF16ToString(name[:]) != "Default" {
			return false
		}
	}
	return true
}

type candidateSet struct {
	pid    uint32
	dialog bool
	hwnd   windows.HWND
	count  int
}

var enumShot = windows.NewCallback(func(hwnd windows.HWND, w *candidateSet) uintptr {
	var pid uint32
	thread, e := windows.GetWindowThreadProcessId(hwnd, &pid)
	if e != nil || pid != w.pid || !windows.IsWindowVisible(hwnd) {
		return 1
	}
	if iconic, _, _ := user32.NewProc("IsIconic").Call(uintptr(hwnd)); iconic != 0 {
		return 1
	}
	var info windows.GUIThreadInfo
	info.Size = uint32(unsafe.Sizeof(info))
	if windows.GetGUIThreadInfo(thread, &info) != nil {
		return 1
	}
	owner, _, _ := getWindow.Call(uintptr(hwnd), 4)
	if owner != 0 {
		if _, err := windows.GetWindowThreadProcessId(windows.HWND(owner), &pid); err != nil || pid != w.pid {
			return 1
		}
	}
	var class [256]uint16
	if _, e := windows.GetClassName(hwnd, &class[0], int32(len(class))); e != nil {
		return 1
	}
	name := windows.UTF16ToString(class[:])
	disabled := false
	if owner != 0 {
		enabled, _, _ := isEnabled.Call(owner)
		disabled = enabled == 0
	}
	dialog := looksLikeDialog(info.Active == hwnd, name, disabled) || owner != 0 && info.Active == hwnd && isLoginPopup(hwnd, name)
	if w.dialog {
		if !dialog {
			return 1
		}
	} else {
		ex, _, _ := getWindowLong.Call(uintptr(hwnd), ^uintptr(19))
		if owner != 0 || name == "#32770" || dialog || ex&0x80 != 0 {
			return 1
		}
	}
	w.count++
	w.hwnd = hwnd
	return 1
})

type shotTarget struct {
	hwnd       windows.HWND
	x, y, w, h int
}

func (p *Process) target(mode string) (shotTarget, string) {
	var t shotTarget
	if mode == "desktop" && p == nil {
		metric := func(index uintptr) int {
			v, _, _ := user32.NewProc("GetSystemMetrics").Call(index)
			return int(int32(v))
		}
		t.x, t.y, t.w, t.h = metric(76), metric(77), metric(78), metric(79)
	} else {
		if p == nil || (mode != "window" && mode != "dialog") {
			return t, "launch_unavailable"
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		id, e := windows.GetProcessId(p.handle)
		event, err := windows.WaitForSingleObject(p.handle, 0)
		var ours, theirs uint32
		if e != nil || err != nil || event != uint32(windows.WAIT_TIMEOUT) || id == 0 || id != p.pid || p.created == (windows.Filetime{}) || creationTime(p.handle) != p.created ||
			windows.ProcessIdToSessionId(id, &theirs) != nil || windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &ours) != nil || ours == 0 || ours != theirs {
			return t, "launch_unavailable"
		}
		c := candidateSet{pid: id, dialog: mode == "dialog"}
		if windows.EnumWindows(enumShot, unsafe.Pointer(&c)) != nil || c.count == 0 {
			return t, mode + "_unavailable"
		}
		if c.count != 1 {
			return t, "ambiguous_window"
		}
		var rect windows.Rect
		ok, _, _ := user32.NewProc("GetWindowRect").Call(uintptr(c.hwnd), uintptr(unsafe.Pointer(&rect)))
		if ok == 0 {
			return t, "window_unavailable"
		}
		t.hwnd = c.hwnd
		t.x, t.y = int(rect.Left), int(rect.Top)
		t.w, t.h = int(rect.Right)-t.x, int(rect.Bottom)-t.y
	}
	if !rdpshot.Size(t.w, t.h) {
		return t, "frame_limit"
	}
	return t, ""
}

type bitmapHeader struct {
	Size          uint32
	Width, Height int32
	Planes, Bits  uint16
	Fields        [6]uint32
}
type boundedPNG struct{ buf bytes.Buffer }

func (b *boundedPNG) Write(data []byte) (int, error) {
	if len(data) > rdpshot.MaxBytes-b.buf.Len() {
		return 0, errors.New("frame_limit")
	}
	return b.buf.Write(data)
}

func (t shotTarget) render() (img *image.RGBA) {
	dc, _, _ := user32.NewProc("GetDC").Call(0)
	if dc == 0 {
		return nil
	}
	defer user32.NewProc("ReleaseDC").Call(0, dc)
	mem, _, _ := gdi.NewProc("CreateCompatibleDC").Call(dc)
	if mem == 0 {
		return nil
	}
	defer gdi.NewProc("DeleteDC").Call(mem)
	head := bitmapHeader{Size: 40, Width: int32(t.w), Height: -int32(t.h), Planes: 1, Bits: 32}
	var bits unsafe.Pointer
	bitmap, _, _ := gdi.NewProc("CreateDIBSection").Call(dc, uintptr(unsafe.Pointer(&head)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bitmap == 0 {
		return nil
	}
	defer gdi.NewProc("DeleteObject").Call(bitmap)
	if bits == nil {
		return nil
	}
	prev, _, _ := gdi.NewProc("SelectObject").Call(mem, bitmap)
	if prev == 0 || prev == ^uintptr(0) {
		return nil
	}
	defer gdi.NewProc("SelectObject").Call(mem, prev)
	pixels := unsafe.Slice((*byte)(bits), 4*t.w*t.h)
	clear(pixels)
	defer clear(pixels)
	var ok uintptr
	if t.hwnd == 0 {
		ok, _, _ = gdi.NewProc("BitBlt").Call(mem, 0, 0, uintptr(t.w), uintptr(t.h), dc, uintptr(t.x), uintptr(t.y), 0x40cc0020)
	} else {
		// Ask only the selected window to paint. No screen rectangle fallback.
		if hung, _, _ := user32.NewProc("IsHungAppWindow").Call(uintptr(t.hwnd)); hung != 0 {
			return nil
		}
		ok, _, _ = user32.NewProc("PrintWindow").Call(uintptr(t.hwnd), mem, 2)
	}
	gdi.NewProc("GdiFlush").Call()
	if ok == 0 {
		return nil
	}
	img = image.NewRGBA(image.Rect(0, 0, t.w, t.h))
	var visible byte
	for i := 0; i < len(pixels); i += 4 {
		visible |= pixels[i] | pixels[i+1] | pixels[i+2]
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = pixels[i+2], pixels[i+1], pixels[i], 255
	}
	if visible == 0 {
		return nil
	}
	return img
}

// PrintWindow is synchronous. Bound the caller and never queue additional
// workers if a window hangs. A late return cannot publish an image.
func Capture(ctx context.Context, p *Process, mode string, live func() bool) ([]byte, string) {
	select {
	case shotSlot <- struct{}{}:
	default:
		return nil, "capture_busy"
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	type result struct {
		data []byte
		code string
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-shotSlot }()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		dpi := user32.NewProc("SetThreadDpiAwarenessContext")
		if dpi.Find() != nil {
			done <- result{code: "desktop_unavailable"}
			return
		}
		old, _, _ := dpi.Call(^uintptr(3))
		if old == 0 {
			done <- result{code: "desktop_unavailable"}
			return
		}
		defer dpi.Call(old)
		valid := func() bool { return ctx.Err() == nil && live() && ScreenAvailable() }
		if !valid() {
			done <- result{code: "desktop_unavailable"}
			return
		}
		target, code := p.target(mode)
		if code != "" {
			done <- result{code: code}
			return
		}
		if !valid() {
			done <- result{code: "desktop_unavailable"}
			return
		}
		img := target.render()
		if img == nil {
			done <- result{code: "capture_failed"}
			return
		}
		defer clear(img.Pix)
		if after, c := p.target(mode); c != "" || after != target || !valid() {
			done <- result{code: "capture_failed"}
			return
		}
		var b boundedPNG
		enc := png.Encoder{CompressionLevel: png.BestSpeed}
		if enc.Encode(&b, img) != nil {
			done <- result{code: "frame_limit"}
			return
		}
		done <- result{data: b.buf.Bytes()}
	}()
	select {
	case res := <-done:
		return res.data, res.code
	case <-ctx.Done():
		return nil, "capture_failed"
	}
}
