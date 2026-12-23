package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

func requireDVCGrantee(t *testing.T, sd *windows.SECURITY_DESCRIPTOR, want string) {
	t.Helper()
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount != 1 {
		t.Fatal("expected exactly one access rule", err)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(acl, 0, &ace); err != nil {
		t.Fatal(err)
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || sid.String() != want ||
		ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Mask == 0 {
		t.Fatal("unexpected access rule")
	}
}

func TestDVCWindowsPipeScope(t *testing.T) {
	l, err := newDVCListener()
	if err != nil {
		t.Fatal(err)
	}
	// Use a disposable name, never connect to the installed proxy.
	l.name += "-test-" + uuid.NewString()
	server, err := l.create(true)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(server)
	sd, err := windows.GetSecurityInfo(server, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if l.logon == l.owner {
		t.Fatal("expected a logon-specific SID")
	}
	requireDVCGrantee(t, sd, l.logon)
	t.Run("PeerIdentity", func(t *testing.T) {
		if os.Getenv("TOOLKIT_DVC_IPC_TEST") != "1" {
			t.Skip("set TOOLKIT_DVC_IPC_TEST=1 in a regular Windows logon to open the private pipe")
		}
		checkDVCPeer(t, l, server)
	})
}

func checkDVCPeer(t *testing.T, l *dvcListener, server windows.Handle) {
	path, err := windows.UTF16PtrFromString(l.name)
	if err != nil {
		t.Fatal(err)
	}
	client, err := windows.CreateFile(path, windows.FILE_READ_DATA|windows.FILE_WRITE_DATA|windows.SYNCHRONIZE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(client)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err = waitDVC(ctx, server); err != nil {
		t.Fatal(err)
	}
	if l.verify(server) {
		t.Fatal("test process accepted as mstsc")
	}
	// Isolate each identity check from the executable check, in this test only.
	l.client = func(string) bool { return true }
	if !l.verify(server) {
		t.Fatal("same logon failed positive control")
	}
	other := *l
	other.logon = "S-1-0-0"
	if other.verify(server) {
		t.Fatal("mismatched logon accepted")
	}
	other = *l
	other.owner = "S-1-0-0"
	if other.verify(server) {
		t.Fatal("mismatched user accepted")
	}
}

func TestDVCWindowsJournalScope(t *testing.T) {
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
		t.Fatal("missing history")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	owner := user.User.Sid.String()
	for _, path := range []string{filepath.Join(h.root, "operations.sqlite3"), filepath.Join(h.root, "mcp-"+h.proxy+"-"+m.Binding+".token"), filepath.Join(ui, "calls.sqlite3")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	for _, root := range []string{h.root, ui} {
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
			if err != nil {
				return err
			}
			sid, _, err := sd.Owner()
			if err != nil || sid.String() != owner {
				t.Fatal("unexpected owner", err)
			}
			requireDVCGrantee(t, sd, owner)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
