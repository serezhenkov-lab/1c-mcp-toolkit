package rdpdesktop

import (
	"os"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Exercise the guard on synthetic controls created and destroyed by this
// test's own GUI thread. No desktop search or cross-process input.
func TestSampleFormGuard(t *testing.T) {
	if os.Getenv("TOOLKIT_TEST_SAMPLE") != "1" {
		t.Skip("requires a local interactive desktop")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	create := func(class string, style, parent, id uintptr) uintptr {
		h, _, _ := createWindow.Call(0, uintptr(unsafe.Pointer(wide(class))), uintptr(unsafe.Pointer(wide("Toolkit · проверка формы"))), style, 120, 120, 300, 190, parent, id, 0, 0)
		if h == 0 {
			t.Fatal("create", class)
		}
		return h
	}
	h := create("STATIC", 0x10c80000, 0, 0)
	defer destroyWindow.Call(h)
	c := sampleControls{root: h, thread: windows.GetCurrentThreadId()}
	c.choice = create("COMBOBOX", 0x50000003, h, 101)
	c.note = create("EDIT", 0x50000800, h, 102)
	c.count = create("STATIC", 0x50000000, h, 103)
	if !c.validControls() {
		t.Fatal("fixture")
	}
	deny := func(name string) {
		t.Helper()
		if c.validControls() {
			t.Fatal("accepted", name)
		}
	}
	c.thread++
	deny("wrong thread")
	c.thread--
	dup := create("EDIT", 0x50000800, h, 102)
	deny("ambiguous")
	destroyWindow.Call(dup)
	sendMessage.Call(c.note, 0xcc, '*', 0)
	deny("masked")
	sendMessage.Call(c.note, 0xcc, 0, 0)
	if !c.validControls() {
		t.Fatal("restored controls")
	}
	user.NewProc("EnableWindow").Call(c.note, 0)
	deny("disabled")
	user.NewProc("EnableWindow").Call(c.note, 1)
	if !c.validControls() {
		t.Fatal("restored enabled")
	}
	if why := c.check(func() bool { return false }); why != "user_required" {
		t.Fatal(why)
	}
	second := create("STATIC", 0x10c80000, 0, 0)
	defer destroyWindow.Call(second)
	if why := c.check(func() bool { return true }); why != "form_inactive" {
		t.Fatal("switched window", why)
	}
	if c.changes != 0 {
		t.Fatal("unexpected effect")
	}
}
