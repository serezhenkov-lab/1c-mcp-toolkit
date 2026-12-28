package rdplaunch

import (
	"testing"

	"golang.org/x/sys/windows"
)

// Exercise the process identity checks without ever reading a desktop.
func TestScreenRejectsStaleProcess(t *testing.T) {
	h := windows.CurrentProcess()
	id := windows.GetCurrentProcessId()
	born := creationTime(h)
	if born == (windows.Filetime{}) || id == 0 {
		t.Fatal("missing test process identity")
	}
	changed := born
	changed.LowDateTime ^= 1
	for _, p := range []*Process{
		nil,
		{handle: h, pid: id + 1, created: born},
		{handle: h, pid: id, created: changed},
		{handle: h, pid: id},
	} {
		for _, mode := range []string{"dialog", "window"} {
			if target, code := p.target(mode); code != "launch_unavailable" || target != (shotTarget{}) {
				t.Fatalf("%s: %q", mode, code)
			}
		}
	}
}

func TestScreenSessionUnavailable(t *testing.T) {
	// A failed session check must stop before selecting any window.
	data, why := Capture(t.Context(), nil, "desktop", func() bool { return false })
	if data != nil || why != "desktop_unavailable" {
		t.Fatalf("unexpected capture result %q", why)
	}
}
