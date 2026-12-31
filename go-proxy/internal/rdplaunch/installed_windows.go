package rdplaunch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unsafe"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

// Never accept a program path, a registry command, a PATH entry or a user
// environment override. Require a Windows-trusted signature in a machine
// installation, then pin both the resolved path and bytes across selection.
type installation struct {
	Platform
	Artifact
}

// The public registration ID must stop matching after a registry edit or
// client replacement, even across separate list_1c and start_1c requests.
// Image pins are fixed-length digests in deterministic directory order.
func installationSet(images []installation) string {
	h := sha256.New()
	for _, image := range images {
		io.WriteString(h, image.Image)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func installedID(db Database, set string) string {
	sum := sha256.Sum256([]byte(db.ID + "\x00" + db.Name + "\x00" + db.Target + "\x00" + set))
	var id uuid.UUID
	copy(id[:], sum[:])
	id[6] = id[6]&0x0f | 0x80 // UUIDv8, application-defined payload
	id[8] = id[8]&0x3f | 0x80
	return id.String()
}

var platformDirectory = regexp.MustCompile("^8\\.[0-9]{1,5}\\.[0-9]{1,5}\\.[0-9]{1,5}$")

func installedPlatforms() ([]installation, error) {
	var roots []string
	for _, id := range []*windows.KNOWNFOLDERID{windows.FOLDERID_ProgramFilesX64, windows.FOLDERID_ProgramFilesX86} {
		base, e := windows.KnownFolderPath(id, 0)
		if e != nil || normalizePath(base) != base {
			return nil, ErrPlatform
		}
		roots = append(roots, filepath.Join(base, "1cv8"))
	}
	return scanInstallations(roots, platformVersion, signedImage)
}

func signedImage(path string) bool {
	name, e := windows.UTF16PtrFromString(path)
	if e != nil {
		return false
	}
	file := windows.WinTrustFileInfo{Size: uint32(unsafe.Sizeof(windows.WinTrustFileInfo{})), FilePath: name}
	data := windows.WinTrustData{Size: uint32(unsafe.Sizeof(windows.WinTrustData{})), UIChoice: windows.WTD_UI_NONE,
		UnionChoice: windows.WTD_CHOICE_FILE, StateAction: windows.WTD_STATEACTION_VERIFY,
		ProvFlags: windows.WTD_CACHE_ONLY_URL_RETRIEVAL, FileOrCatalogOrBlobOrSgnrOrCert: unsafe.Pointer(&file)}
	e = windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, &data)
	data.StateAction = windows.WTD_STATEACTION_CLOSE
	windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, &data)
	return e == nil
}

func scanInstallations(roots []string, version func(string) string, trusted func(string) bool) ([]installation, error) {
	var images []installation
	for _, root := range roots {
		info, e := os.Lstat(root)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, ErrPlatform
		}
		dirs, e := os.ReadDir(root)
		if e != nil || len(dirs) > 512 {
			return nil, ErrPlatform
		}
		for _, d := range dirs {
			if !d.IsDir() || !platformDirectory.MatchString(d.Name()) {
				continue
			}
			for _, client := range []string{"1cv8", "1cv8c"} {
				path := filepath.Join(root, d.Name(), "bin", client+".exe")
				a, ok := installedArtifact(path, d.Name(), version, trusted)
				if !ok {
					continue
				}
				pin := sha256.Sum256([]byte(strings.ToLower(path) + "\x00" + a.SHA256))
				images = append(images, installation{Platform{Version: d.Name(), Client: client, Image: hex.EncodeToString(pin[:])}, a})
				if len(images) > 128 {
					return nil, ErrPlatform
				}
			}
		}
	}
	return images, nil
}

func installedArtifact(path, want string, version func(string) string, trusted func(string) bool) (Artifact, bool) {
	var files heldFiles
	defer files.close()
	f, e := files.open(path, false)
	if e != nil || version(path) != want || !trusted(path) {
		return Artifact{}, false
	}
	h := sha256.New()
	const limit = 512 << 20
	n, e := io.Copy(h, io.LimitReader(f, limit+1))
	if e != nil || n == 0 || n > limit {
		return Artifact{}, false
	}
	return Artifact{Path: path, SHA256: hex.EncodeToString(h.Sum(nil))}, true
}
