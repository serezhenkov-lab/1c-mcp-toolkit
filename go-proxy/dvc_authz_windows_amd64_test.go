package main

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

// Layouts from authz.h. LUID is passed by value in one x64 argument.
type dvcAccessRequest struct {
	desired  uint32
	self     *windows.SID
	objects  uintptr
	length   uint32
	optional uintptr
}

type dvcAccessReply struct {
	length                 uint32
	granted, audit, status *uint32
}

func TestDVCWindowsAuthz(t *testing.T) {
	dll := windows.NewLazySystemDLL("authz.dll")
	const noAudit = 1
	const skipTokenGroups = 2
	var manager windows.Handle
	if ok, _, err := dll.NewProc("AuthzInitializeResourceManager").Call(noAudit, 0, 0, 0, 0, uintptr(unsafe.Pointer(&manager))); ok == 0 {
		t.Fatal(err)
	}
	defer dll.NewProc("AuthzFreeResourceManager").Call(uintptr(manager))
	// SID-only contexts need no account, password or domain lookup. They do
	// not simulate group membership, privileges or a second interactive logon.
	sidContext := func(name string) windows.Handle {
		t.Helper()
		sid, err := windows.StringToSid(name)
		if err != nil {
			t.Fatal(err)
		}
		var ctx windows.Handle
		if ok, _, err := dll.NewProc("AuthzInitializeContextFromSid").Call(skipTokenGroups, uintptr(unsafe.Pointer(sid)), uintptr(manager), 0, 0, 0, uintptr(unsafe.Pointer(&ctx))); ok == 0 {
			t.Fatal(err)
		}
		return ctx
	}
	free := dll.NewProc("AuthzFreeContext")
	l, err := newDVCListener()
	if err != nil {
		t.Fatal(err)
	}
	user := sidContext(l.owner)
	defer free.Call(uintptr(user))
	logon := sidContext(l.logon)
	defer free.Call(uintptr(logon))
	foreign := sidContext("S-1-5-21-170001-170002-170003-1670")
	defer free.Call(uintptr(foreign))
	var owner windows.Handle
	// A sandbox token can be further restricted even for its own logon.
	if os.Getenv("TOOLKIT_DVC_IPC_TEST") == "1" {
		token, err := windows.OpenCurrentProcessToken()
		if err != nil {
			t.Fatal(err)
		}
		defer token.Close()
		if ok, _, err := dll.NewProc("AuthzInitializeContextFromToken").Call(0, uintptr(token), uintptr(manager), 0, 0, 0, uintptr(unsafe.Pointer(&owner))); ok == 0 {
			t.Fatal(err)
		}
		defer free.Call(uintptr(owner))
	}
	access := dll.NewProc("AuthzAccessCheck")
	check := func(sd *windows.SECURITY_DESCRIPTOR, ctx windows.Handle, allow bool) {
		t.Helper()
		for _, mask := range []uint32{windows.FILE_READ_DATA, windows.FILE_WRITE_DATA} {
			req := dvcAccessRequest{desired: mask}
			var granted, status uint32
			reply := dvcAccessReply{length: 1, granted: &granted, status: &status}
			ok, _, err := access.Call(0, uintptr(ctx), uintptr(unsafe.Pointer(&req)), 0, uintptr(unsafe.Pointer(sd)), 0, 0, uintptr(unsafe.Pointer(&reply)), 0)
			if ok == 0 {
				t.Fatal("AuthzAccessCheck", err)
			}
			if allow && (status != 0 || granted&mask != mask) || !allow && (status != uint32(windows.ERROR_ACCESS_DENIED) || granted != 0) {
				t.Fatalf("allow=%t mask=%x granted=%x status=%d", allow, mask, granted, status)
			}
		}
	}
	const info = windows.DACL_SECURITY_INFORMATION | windows.OWNER_SECURITY_INFORMATION | windows.GROUP_SECURITY_INFORMATION
	l.name += "-authz-" + uuid.NewString()
	pipe, err := l.create(true)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(pipe)
	sd, err := windows.GetSecurityInfo(pipe, windows.SE_KERNEL_OBJECT, info)
	if err != nil {
		t.Fatal(err)
	}
	if owner != 0 {
		check(sd, owner, true)
	}
	check(sd, logon, true)
	check(sd, user, false) // The user SID alone lacks the logon SID.
	check(sd, foreign, false)
	h := testDVCHub(t)
	m := testHello()
	w := localDVC(t, h)
	readyDVC(t, h, w, boundDVC(t, h, w, m, nil))
	ui := filepath.Join(t.TempDir(), "monitor")
	if err := privateMonitorDir(ui); err != nil {
		t.Fatal(err)
	}
	history := openHistory(filepath.Join(ui, "calls.sqlite3"), map[string]channelInfo{}, defaultLimits)
	t.Cleanup(history.close)
	if history.db == nil {
		t.Fatal("history unavailable")
	}
	for _, path := range []string{h.root, filepath.Join(h.root, "operations.sqlite3"), filepath.Join(h.root, "mcp-"+h.proxy+"-"+m.Binding+".token"), ui, filepath.Join(ui, "calls.sqlite3")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info)
		if err != nil {
			t.Fatal(err)
		}
		if owner != 0 {
			check(sd, owner, true)
		}
		check(sd, user, true)
		check(sd, foreign, false)
	}
}
