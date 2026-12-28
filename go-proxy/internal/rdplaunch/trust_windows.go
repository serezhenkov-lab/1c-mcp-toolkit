package rdplaunch

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unsafe"

	"golang.org/x/sys/windows"
)

func normalizePath(path string) string {
	path = strings.TrimSuffix(filepath.FromSlash(path), `\`)
	if len(path) <= 3 || len(path) > 1024 || !filepath.IsAbs(path) || len(filepath.VolumeName(path)) != 2 ||
		!filepath.IsLocal(path[3:]) || strings.ContainsAny(path[3:], `:"*?<>|`) || strings.IndexFunc(path, unicode.IsControl) >= 0 ||
		filepath.Clean(path) != path {
		return ""
	}
	for part := range strings.SplitSeq(path[3:], `\`) {
		if strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return ""
		}
	}
	return path
}

// Retain each local directory without delete sharing so an ancestor cannot
// be renamed between verification and use. The executable and EPF also deny
// writes. The database is opened for attributes only and may be written by 1C.
type heldFiles []*os.File

func (files *heldFiles) close() {
	for i := len(*files) - 1; i >= 0; i-- {
		(*files)[i].Close()
	}
	*files = nil
}

func (files *heldFiles) open(path string, database bool) (*os.File, error) {
	if path == "" || normalizePath(path) != path {
		return nil, ErrDenied
	}
	root, _ := windows.UTF16PtrFromString(path[:3])
	if windows.GetDriveType(root) != windows.DRIVE_FIXED {
		return nil, ErrDenied
	}
	current := path[:3]
	for part := range strings.SplitSeq(path[3:], `\`) {
		current = filepath.Join(current, part)
		last := current == path
		name, _ := windows.UTF16PtrFromString(current)
		access, share := uint32(windows.FILE_READ_ATTRIBUTES), uint32(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
		if last && !database {
			access, share = windows.GENERIC_READ, windows.FILE_SHARE_READ
		}
		h, e := windows.CreateFile(name, access, share, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if e != nil {
			return nil, ErrDenied
		}
		f := os.NewFile(uintptr(h), "verified")
		*files = append(*files, f)
		var info windows.ByHandleFileInformation
		if windows.GetFileInformationByHandle(h, &info) != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
			(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) == last {
			return nil, ErrDenied
		}
		if last {
			if info.NumberOfLinks != 1 {
				return nil, ErrDenied
			}
			return f, nil
		}
	}
	return nil, ErrDenied
}

func (files *heldFiles) verify(a Artifact) bool {
	if len(a.SHA256) != 64 {
		return false
	}
	f, e := files.open(a.Path, false)
	if e != nil {
		return false
	}
	h := sha256.New()
	const limit = 512 << 20
	n, e := io.Copy(h, io.LimitReader(f, limit+1))
	return e == nil && n > 0 && n <= limit && strings.EqualFold(hex.EncodeToString(h.Sum(nil)), a.SHA256)
}

func (files *heldFiles) platform(a Artifact, version func(string) string) (Platform, error) {
	base := strings.ToLower(filepath.Base(a.Path))
	if (base != "1cv8.exe" && base != "1cv8c.exe") || !files.verify(a) {
		return Platform{}, ErrPlatform
	}
	v := version(a.Path)
	if v == "" {
		return Platform{}, ErrPlatform
	}
	return Platform{Version: v, Client: strings.TrimSuffix(base, ".exe")}, nil
}

// Use the pinned image resource, not a path component, as the actual version.
func platformVersion(path string) string {
	size, e := windows.GetFileVersionInfoSize(path, nil)
	if e != nil || size == 0 || size > 4<<20 {
		return ""
	}
	data := make([]byte, size)
	ptr := unsafe.Pointer(&data[0])
	if windows.GetFileVersionInfo(path, 0, size, ptr) != nil {
		return ""
	}
	var info *windows.VS_FIXEDFILEINFO
	var n uint32
	if windows.VerQueryValue(ptr, `\`, unsafe.Pointer(&info), &n) != nil || info == nil ||
		uintptr(n) < unsafe.Sizeof(*info) || info.Signature != 0xfeef04bd || info.FileVersionMS>>16 != 8 {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d.%d", info.FileVersionMS>>16, info.FileVersionMS&65535, info.FileVersionLS>>16, info.FileVersionLS&65535)
}
