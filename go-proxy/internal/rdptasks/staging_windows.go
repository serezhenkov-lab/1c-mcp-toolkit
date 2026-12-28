package rdptasks

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

//go:embed demo.bat
var batch []byte

//go:embed demo.ps1
var powershell []byte

type stage struct {
	dir, name      string
	root           *os.Root
	script, report *os.File
	parents        []windows.Handle
}

// Windows can return an 8.3 alias for the user's temporary directory.
// Expand only names, never resolve a junction into an accepted destination.
func (s *stage) stagingParent(parent string) (string, error) {
	parent = filepath.Clean(parent)
	if len(parent) < 3 || !filepath.IsAbs(parent) || len(filepath.VolumeName(parent)) != 2 || strings.ContainsRune(parent, 0) {
		return "", ErrStage
	}
	drive, _ := windows.UTF16PtrFromString(parent[:3])
	if windows.GetDriveType(drive) != windows.DRIVE_FIXED {
		return "", ErrStage
	}
	// Hold each directory without delete sharing until the report is gone.
	current := parent[:3]
	for part := range strings.SplitSeq(parent[3:], `\`) {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		name, _ := windows.UTF16PtrFromString(current)
		h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
			nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err != nil {
			return "", ErrStage
		}
		s.parents = append(s.parents, h)
		var info windows.ByHandleFileInformation
		if windows.GetFileInformationByHandle(h, &info) != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
			info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return "", ErrStage
		}
	}
	p, err := windows.UTF16PtrFromString(parent)
	if err != nil {
		return "", ErrStage
	}
	buf := make([]uint16, 32768)
	n, err := windows.GetLongPathName(p, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return "", ErrStage
	}
	return windows.UTF16ToString(buf[:n]), nil
}

// A fresh private directory contains precisely the embedded demo and the
// output handle supplied to the child. No upload or user file is a source.
func prepare(name string, body []byte) (*stage, error) {
	s := &stage{}
	ready := false
	defer func() {
		if !ready {
			s.close()
		}
	}()
	parent, err := s.stagingParent(os.TempDir())
	if err != nil {
		return nil, ErrStage
	}
	user, e := windows.GetCurrentProcessToken().GetTokenUser()
	if e != nil {
		return nil, ErrStage
	}
	sid := user.User.Sid.String()
	sd, e := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")")
	if e != nil {
		return nil, ErrStage
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	dir := filepath.Join(parent, "ToolkitDemo-"+rand.Text())
	p, e := windows.UTF16PtrFromString(dir)
	if e != nil || windows.CreateDirectory(p, &sa) != nil {
		return nil, ErrStage
	}
	s.dir = dir
	resolved, e := filepath.EvalSymlinks(dir)
	if e != nil || !strings.EqualFold(resolved, dir) {
		return nil, ErrStage
	}
	actual, e := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if e != nil || actual.String() != sd.String() {
		return nil, ErrStage
	}
	s.root, e = os.OpenRoot(dir)
	if e != nil {
		return nil, ErrStage
	}
	f, e := s.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return nil, ErrStage
	}
	s.name = name
	_, e = f.Write(body)
	if f.Close() != nil || e != nil {
		return nil, ErrStage
	}
	s.script, e = pin(filepath.Join(dir, name), body)
	if e != nil {
		return nil, ErrStage
	}
	s.report, e = s.root.OpenFile("report.txt", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if e != nil {
		return nil, ErrStage
	}
	ready = true
	return s, nil
}

func pin(path string, want []byte) (*os.File, error) {
	name, e := windows.UTF16PtrFromString(path)
	if e != nil {
		return nil, ErrStage
	}
	h, e := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if e != nil {
		return nil, ErrStage
	}
	f := os.NewFile(uintptr(h), "demo")
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil || info.NumberOfLinks != 1 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		f.Close()
		return nil, ErrStage
	}
	got, e := io.ReadAll(io.LimitReader(f, int64(len(want)+1)))
	if e != nil || !bytes.Equal(got, want) {
		f.Close()
		return nil, ErrStage
	}
	return f, nil
}

func (s *stage) close() {
	if s.report != nil {
		s.report.Close()
		s.root.Remove("report.txt")
	}
	if s.script != nil {
		s.script.Close()
	}
	if s.root != nil {
		if s.name != "" {
			s.root.Remove(s.name)
		}
		s.root.Close()
	}
	if s.dir != "" {
		os.Remove(s.dir)
	}
	for i := len(s.parents) - 1; i >= 0; i-- {
		windows.CloseHandle(s.parents[i])
	}
	s.parents = nil
}

// Only the count, logical name and checksum survive successful verification.
func (s *stage) verify(count int) string {
	var want bytes.Buffer
	for i := 1; i <= count; i++ {
		fmt.Fprintf(&want, "row %d\r\n", i)
	}
	if _, e := s.report.Seek(0, 0); e != nil {
		return ""
	}
	got, e := io.ReadAll(io.LimitReader(s.report, 1024))
	if e != nil || !bytes.Equal(got, want.Bytes()) {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(got))
}
