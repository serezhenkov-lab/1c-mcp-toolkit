package rdpfiles

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Paths in the configuration are local DOS paths. Once opened, directories are
// pinned against rename. No operation on an untrusted leaf resolves a DOS path.
type directory struct {
	file *os.File
	path string
}

const (
	dirShare   = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE
	readAccess = windows.FILE_GENERIC_READ
	editAccess = readAccess | windows.FILE_GENERIC_WRITE | windows.DELETE
)

func localPath(path string) bool {
	if len(path) < 4 || len(path) > 260 || path[1:3] != ":\\" || !filepath.IsAbs(path) ||
		filepath.Clean(path) != path || strings.ContainsAny(path[3:], ":*?\"<>|/~\x00") {
		return false
	}
	for _, part := range strings.Split(path[3:], "\\") {
		if !filepath.IsLocal(part) || strings.TrimRight(part, " .") != part {
			return false
		}
	}
	return true
}

func info(f *os.File) (windows.ByHandleFileInformation, error) {
	var i windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &i)
	runtime.KeepAlive(f)
	if err != nil || i.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return i, ErrDenied
	}
	return i, nil
}

// The object ID and creation time distinguish a replacement at the same name,
// even if the new file has the same length and bytes.
func fileID(i windows.ByHandleFileInformation) string {
	return digest([5]uint32{i.VolumeSerialNumber, i.FileIndexHigh, i.FileIndexLow, i.CreationTime.HighDateTime, i.CreationTime.LowDateTime})
}

func sizeOf(i windows.ByHandleFileInformation) int64 {
	return int64(i.FileSizeHigh)<<32 | int64(i.FileSizeLow)
}

func realPath(f *os.File) string {
	var buf [1024]uint16
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], uint32(len(buf)), 0)
	runtime.KeepAlive(f)
	if err != nil || n >= uint32(len(buf)) {
		return ""
	}
	return strings.TrimPrefix(windows.UTF16ToString(buf[:n]), "\\\\?\\")
}

// Each call resolves exactly one component. FILE_OPEN_REPARSE_POINT prevents
// following the final reparse point even when it appeared during the call.
func openAt(parent *os.File, name string, dir bool, access, share, disposition uint32, sd *windows.SECURITY_DESCRIPTOR) (*os.File, error) {
	u, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, ErrDenied
	}
	oa := windows.OBJECT_ATTRIBUTES{ObjectName: u, Attributes: windows.OBJ_CASE_INSENSITIVE, SecurityDescriptor: sd}
	oa.Length = uint32(unsafe.Sizeof(oa))
	if parent != nil {
		oa.RootDirectory = windows.Handle(parent.Fd())
		oa.Attributes |= windows.OBJ_DONT_REPARSE
	}
	typ := uint32(windows.FILE_NON_DIRECTORY_FILE)
	if dir {
		typ = windows.FILE_DIRECTORY_FILE
	}
	var h windows.Handle
	err = windows.NtCreateFile(&h, access, &oa, &windows.IO_STATUS_BLOCK{}, nil, 0, share, disposition,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|typ, 0, 0)
	runtime.KeepAlive(parent)
	if err != nil {
		if errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND) {
			return nil, ErrMissing
		}
		if errors.Is(err, windows.STATUS_OBJECT_NAME_COLLISION) {
			return nil, ErrExists
		}
		return nil, ErrDenied
	}
	f := os.NewFile(uintptr(h), "rdpfile")
	i, err := info(f)
	if err != nil || (!dir && i.NumberOfLinks != 1) || (i.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != dir {
		f.Close()
		return nil, ErrDenied
	}
	return f, nil
}

func openDirectory(path string) (*directory, error) {
	drive, err := windows.UTF16PtrFromString(path[:3])
	if err != nil || windows.GetDriveType(drive) != windows.DRIVE_FIXED {
		return nil, ErrDenied
	}
	f, err := openAt(nil, "\\??\\"+path[:3], true, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, dirShare, windows.FILE_OPEN, nil)
	if err != nil {
		return nil, ErrDenied
	}
	var fs [32]uint16
	if windows.GetVolumeInformationByHandle(windows.Handle(f.Fd()), nil, 0, nil, nil, nil, &fs[0], uint32(len(fs))) != nil || windows.UTF16ToString(fs[:]) != "NTFS" {
		f.Close()
		return nil, ErrDenied
	}
	parts := strings.Split(path[3:], "\\")
	for j, part := range parts {
		access := uint32(windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE)
		if j == len(parts)-1 {
			access = readAccess
		}
		child, err := openAt(f, part, true, access, dirShare, windows.FILE_OPEN, nil)
		f.Close()
		if err != nil {
			return nil, ErrDenied
		}
		f = child
	}
	d := &directory{f, path}
	if !d.valid() {
		f.Close()
		return nil, ErrDenied
	}
	return d, nil
}

func (d *directory) valid() bool {
	if d == nil {
		return false
	}
	_, err := info(d.file)
	return err == nil && strings.EqualFold(realPath(d.file), d.path)
}

// Besides blocking links, require the normalized long name. This rejects an
// 8.3 alias of a file whose actual name is outside the permitted set.
func (d *directory) open(name string, access, share, disposition uint32) (*os.File, error) {
	if !d.valid() {
		return nil, ErrDenied
	}
	f, err := openAt(d.file, name, false, access, share, disposition, nil)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(realPath(f), filepath.Join(d.path, name)) {
		f.Close()
		return nil, ErrDenied
	}
	return f, nil
}

func (d *directory) read(name string) (*os.File, error) {
	return d.open(name, readAccess, windows.FILE_SHARE_READ, windows.FILE_OPEN)
}

// Keep staging and receipts in a private directory on the receiving volume.
// Never modify the permissions of a pre-existing, untrusted directory.
func privateDirectory(parent *directory) (*directory, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, ErrDenied
	}
	sid := user.User.Sid
	sd, err := windows.SecurityDescriptorFromString("O:" + sid.String() + "D:P(A;OICI;FA;;;" + sid.String() + ")")
	if err != nil {
		return nil, ErrDenied
	}
	const name = ".rdpfiles-v1"
	f, err := openAt(parent.file, name, true, readAccess, dirShare, windows.FILE_OPEN_IF, sd)
	if err != nil {
		return nil, err
	}
	d := &directory{f, filepath.Join(parent.path, name)}
	actual, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || !d.valid() || !privateACL(actual, sid) {
		f.Close()
		return nil, ErrDenied
	}
	return d, nil
}

func privateACL(sd *windows.SECURITY_DESCRIPTOR, expected *windows.SID) bool {
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.Equals(expected) {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount != 1 {
		return false
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	return windows.GetAce(acl, 0, &ace) == nil && ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE &&
		ace.Header.AceFlags == windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE &&
		(*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(expected)
}

func (d *directory) freeBytes() (uint64, error) {
	drive, err := windows.UTF16PtrFromString(d.path[:3])
	if err != nil {
		return 0, ErrSpace
	}
	var free uint64
	if windows.GetDiskFreeSpaceEx(drive, &free, nil, nil) != nil {
		return 0, ErrSpace
	}
	return free, nil
}

func removeByHandle(f *os.File) error {
	deleteFile := byte(1)
	err := windows.NtSetInformationFile(windows.Handle(f.Fd()), &windows.IO_STATUS_BLOCK{}, &deleteFile, 1, windows.FileDispositionInformation)
	runtime.KeepAlive(f)
	if err != nil {
		return ErrIO
	}
	return nil
}

// FILE_RENAME_INFORMATION, relative to a pinned directory. The source is the
// handle just hashed, and ReplaceIfExists stays zero. No check-then-MoveFile.
func (d *directory) publish(f *os.File, name string) error {
	var rename struct {
		Replace uint32
		Root    windows.Handle
		Length  uint32
		Name    [256]uint16
	}
	u, err := windows.UTF16FromString(name)
	if err != nil || len(u) > len(rename.Name) || !d.valid() {
		return ErrDenied
	}
	rename.Root = windows.Handle(d.file.Fd())
	rename.Length = uint32(2 * (len(u) - 1))
	copy(rename.Name[:], u)
	err = windows.NtSetInformationFile(windows.Handle(f.Fd()), &windows.IO_STATUS_BLOCK{},
		(*byte)(unsafe.Pointer(&rename)), uint32(unsafe.Offsetof(rename.Name))+rename.Length, windows.FileRenameInformation)
	runtime.KeepAlive(f)
	runtime.KeepAlive(d)
	if errors.Is(err, windows.STATUS_OBJECT_NAME_COLLISION) {
		return ErrExists
	}
	if err != nil {
		return ErrIO
	}
	return nil
}
