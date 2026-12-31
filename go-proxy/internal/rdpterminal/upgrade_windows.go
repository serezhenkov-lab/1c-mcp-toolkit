package rdpterminal

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdpfiles"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
)

// ChangeLegacyPolicy is a local installer action only. It never writes a
// certificate, borrows the PC token or turns an absent peer into a new pair.
// The other owner must confirm independently before the next handshake.
func ChangeLegacyPolicy(peerHash, policyHash, terminalHash string, rollback bool) error {
	if rdpenv.Dev {
		return rdplink.ErrDenied
	}
	dir, err := rdplink.ProfileDir(false)
	if err != nil {
		return err
	}
	// Pin the identities against replacement and revocation while comparing
	// the exact pair displayed by the wizard. Do not read private key data
	// here. OpenProfile performs the usual identity and ACL checks.
	for _, name := range []string{"identity.pem", "peer-pc.json"} {
		f, e := pinSetupFile(filepath.Join(dir, name), false)
		if e != nil {
			return rdplink.ErrDenied
		}
		defer f.Close()
		if name == "peer-pc.json" && !matchesSetupFile(f, peerHash) {
			return rdplink.ErrDenied
		}
	}
	p, err := rdplink.OpenProfile(false, false)
	if err != nil || rdplink.Fingerprint(p.DER()) != terminalHash {
		return rdplink.ErrDenied
	}
	peer, err := p.Peer("pc")
	if err != nil || peer.Token != "" {
		return rdplink.ErrDenied
	}
	// Use the same exclusive reservation as rdpops.Open, but never invoke
	// crash recovery, update a row, or mark an unknown outcome reviewed.
	lock, err := pinSetupFile(filepath.Join(dir, "operations.lock"), true)
	if err != nil {
		return rdpops.ErrBusy
	}
	defer lock.Close()
	if n, e := rdpops.Unresolved(dir); e != nil || n != 0 {
		return rdpops.ErrBusy
	}
	active := func() bool {
		_, e := os.Lstat(filepath.Join(dir, "pending-pair.json"))
		return errors.Is(e, os.ErrNotExist) && peer.Trusted()
	}
	if !active() {
		return rdplink.ErrDenied
	}
	path := filepath.Join(dir, "policy.json")
	backup := filepath.Join(dir, "legacy-"+rdpops.Hash(peer.PairID(), peerHash, policyHash)+".bak")
	absent := policyHash == "absent"
	var old Policy
	var original []byte
	if rollback {
		f, e := pinSetupFile(backup, false)
		if e != nil {
			return rdplink.ErrProfile
		}
		defer f.Close()
		original, err = io.ReadAll(io.LimitReader(f, 16385))
	} else if absent {
		original = []byte("absent")
	} else {
		original, err = rdpfiles.ReadReportPolicy(dir)
	}
	if err != nil || len(original) > 16384 {
		return rdplink.ErrProfile
	}
	if absent {
		if string(original) != "absent" {
			return rdplink.ErrDenied
		}
	} else {
		data := bytes.TrimSpace(bytes.TrimPrefix(original, []byte("\xef\xbb\xbf")))
		if rdplink.Fingerprint(original) != policyHash || len(data) == 0 || data[0] != '{' ||
			rdplink.Decode(data, &old) != nil || old.ConfirmedPair != "" || len(old.Reports) > 8 {
			return rdplink.ErrDenied
		}
		if _, err := old.Access.Caps(old.Allow); err != nil {
			return err
		}
		ids := map[string]bool{}
		for _, report := range old.Reports {
			if _, err := report.Compile(); err != nil || ids[report.ID] {
				return rdplink.ErrDenied
			}
			ids[report.ID] = true
		}
	}
	unchanged := func() bool {
		if !active() {
			return false
		}
		if absent {
			_, e := os.Lstat(path)
			return errors.Is(e, os.ErrNotExist)
		}
		data, e := rdpfiles.ReadReportPolicy(dir)
		return e == nil && bytes.Equal(data, original)
	}
	if !rollback && !unchanged() {
		return rdplink.ErrDenied
	}
	access, roots, err := rdplink.ConfirmedAccess(peer)
	if err != nil {
		return err
	}
	// Keep the owner's catalog, including its file digests and versions.
	// The default exchange is empty. Never import old paths or CSV files.
	updated, err := json.Marshal(Policy{Access: access, Roots: roots, Reports: old.Reports})
	if err != nil || len(updated) > 16384 {
		return rdplink.ErrProfile
	}
	if rollback {
		stillUpgraded := func() bool {
			data, e := rdpfiles.ReadReportPolicy(dir)
			return e == nil && bytes.Equal(data, updated) && active()
		}
		if absent {
			if !stillUpgraded() {
				return rdplink.ErrDenied
			}
			return os.Remove(path)
		}
		return publishGrant(path, original, true, stillUpgraded)
	}
	// Check the same store that Open will use before replacing the grant.
	store, err := roots.Open(dir)
	if err != nil {
		return err
	}
	store.Close()
	if err = publishGrant(backup, original, false, unchanged); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	saved, err := pinSetupFile(backup, false)
	if err != nil {
		return rdplink.ErrProfile
	}
	defer saved.Close()
	if !matchesSetupFile(saved, rdplink.Fingerprint(original)) {
		return rdplink.ErrProfile
	}
	return publishGrant(path, updated, !absent, unchanged)
}

func matchesSetupFile(f *os.File, expected string) bool {
	data, e := io.ReadAll(io.LimitReader(f, 16385))
	return e == nil && len(data) <= 16384 && rdplink.Fingerprint(data) == expected
}

func pinSetupFile(path string, lock bool) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	access, share, disposition := uint32(windows.GENERIC_READ), uint32(windows.FILE_SHARE_READ), uint32(windows.OPEN_EXISTING)
	if lock {
		access, share, disposition = access|windows.GENERIC_WRITE, 0, windows.OPEN_ALWAYS
	}
	h, err := windows.CreateFile(name, access, share, nil, disposition, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil || info.NumberOfLinks != 1 ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		windows.CloseHandle(h)
		return nil, rdplink.ErrProfile
	}
	return os.NewFile(uintptr(h), path), nil
}
