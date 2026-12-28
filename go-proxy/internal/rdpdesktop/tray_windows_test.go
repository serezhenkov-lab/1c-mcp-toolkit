package rdpdesktop

import (
	"encoding/binary"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestSessionControls(t *testing.T) {
	var got []Event
	c := controls{session: 33, emit: func(e Event) { got = append(got, e) }}
	c.send(Ready)
	for _, e := range []uintptr{windows.WTS_SESSION_LOCK, windows.WTS_SESSION_UNLOCK, windows.WTS_SESSION_REMOTE_CONTROL} {
		c.sessionChange(e, 33)
	}
	c.sessionChange(windows.WTS_SESSION_LOGOFF, 32)
	c.sessionChange(windows.WTS_REMOTE_DISCONNECT, 34)
	selectItem := func(e Event) {
		t.Helper()
		if !slices.ContainsFunc(c.items(), func(i item) bool { return i.id == e && i.text != "" }) {
			t.Fatalf("missing menu command %d", e)
		}
		c.send(e)
	}
	selectItem(Pause)
	c.sessionChange(windows.WTS_REMOTE_DISCONNECT, 33)
	c.sessionChange(windows.WTS_REMOTE_CONNECT, 33)
	selectItem(Resume)
	selectItem(Review)
	selectItem(Revoke)
	c.sessionChange(windows.WTS_REMOTE_CONNECT, 33)
	if slices.ContainsFunc(c.items(), func(i item) bool { return i.id == Resume || i.id == Pause }) {
		t.Fatal("revocation can be resumed")
	}
	selectItem(Exit)
	c.sessionChange(windows.WTS_SESSION_LOGOFF, 33)
	c.sessionChange(windows.WTS_REMOTE_CONNECT, 33)
	if !slices.Equal(got, []Event{Ready, Pause, Disconnected, Reconnected, Resume, Review, Revoke, Exit}) {
		t.Fatal(got)
	}
}

func TestLocalInstance(t *testing.T) {
	name := fmt.Sprintf("Toolkit.Test.RDPAgent.%d", os.Getpid())
	h, err := acquireInstance(name)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := acquireInstance(name); err != ErrAlreadyRunning || other != 0 {
		t.Fatal(other, err)
	}
	if err := windows.CloseHandle(h); err != nil {
		t.Fatal(err)
	}
	h, err = acquireInstance(name)
	if err != nil {
		t.Fatal(err)
	}
	windows.CloseHandle(h)
}

func TestStatusBounds(t *testing.T) {
	text, tip := displayText("Пауза\nПара\r\nПервая строка\x00ещё")
	if windows.UTF16ToString(tip[:]) != "Пауза" || text != "Пауза\r\nПара\r\nПервая строка�ещё" {
		t.Fatal(text)
	}
	text, tip = displayText(strings.Repeat("а", 108) + strings.Repeat("🟢", 2000))
	if tip[len(tip)-1] != 0 || strings.Contains(windows.UTF16ToString(tip[:]), "�") ||
		len(utf16.Encode([]rune(text))) > 2048 || strings.Contains(text, "�") || !strings.HasSuffix(text, "…") {
		t.Fatal("truncated UTF-16")
	}
}

func TestTrayIcons(t *testing.T) {
	for _, paused := range []bool{false, true} {
		bits := iconBits(paused)
		pixel := func(x, y int) uint32 {
			return binary.LittleEndian.Uint32(bits[40+((31-y)*32+x)*4:])
		}
		if pixel(0, 0) != 0 || pixel(16, 0)>>24 != 255 || bits[40+32*32*4]&0x80 == 0 {
			t.Fatal("invalid alpha or AND mask")
		}
		if paused {
			if pixel(10, 16) != pixel(21, 16) || pixel(10, 16) == pixel(16, 16) {
				t.Fatal("missing pause bars")
			}
		} else if pixel(8, 8) != 0xffffffff || pixel(16, 22) != 0xffffffff || pixel(8, 22) == 0xffffffff {
			t.Fatal("missing T")
		}
		// Create and release a private HICON, without any window or tray entry.
		icon := createTrayIcon(paused)
		if icon == 0 {
			t.Fatal("invalid icon resource")
		}
		if ok, _, err := destroyIcon.Call(icon); ok == 0 {
			t.Fatal(err)
		}
	}
}

func TestWin32Bindings(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) == 8 && (unsafe.Sizeof(windowClass{}) != 72 || unsafe.Sizeof(message{}) != 48 || unsafe.Sizeof(notifyIconData{}) != 976) {
		t.Fatal("unexpected Win64 UI layout")
	}
	// Resolve symbols, without calling any UI or WTS entry point.
	for _, p := range []*windows.LazyProc{registerClass, unregisterClass, createWindow, destroyWindow, defWindow, registerMessage, getMessage,
		postMessage, sendMessage, translateMessage, dispatchMessage, setTimer, killTimer, getClientRect, moveWindow, showWindow, setWindowText,
		loadIcon, createIconFromResource, destroyIcon, loadCursor, getCursor, foreground, createMenu, appendMenu, trackMenu, destroyMenu, endMenu, stockObject, notifyIcon,
		registerSession, unregisterSession, openChannel, queryChannel, closeChannel} {
		if err := p.Find(); err != nil {
			t.Fatal(err)
		}
	}
}
