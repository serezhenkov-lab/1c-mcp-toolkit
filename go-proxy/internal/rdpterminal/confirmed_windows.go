package rdpterminal

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"toolkit-proxy/internal/rdplink"
)

// InstallConfirmedPolicy completes a new pairing after explicit consent.
// Never replace an existing binding, owner policy or registered catalog.
// Publish a complete file in one step; a crash cannot expose a partial grant.
func InstallConfirmedPolicy(p *rdplink.Profile, peer *rdplink.Peer) error {
	if p == nil || p.PC || !peer.Trusted() {
		return rdplink.ErrDenied
	}
	current, err := p.Peer("pc")
	if err != nil || current.PairID() != peer.PairID() || peer.Name != "pc" || peer.Token != "" {
		return rdplink.ErrDenied
	}
	access, roots, err := rdplink.ConfirmedAccess(current)
	if err != nil {
		return err
	}
	b, err := json.Marshal(Policy{Access: access, Roots: roots})
	if err != nil {
		return err
	}
	if err = publishGrant(filepath.Join(p.Dir, "policy.json"), b, false, current.Trusted); err != nil {
		var old Policy
		if !errors.Is(err, os.ErrExist) || p.LoadPolicy(&old) != nil ||
			old.Access != access || old.Roots != roots || len(old.Allow) != 0 {
			return rdplink.ErrProfile
		}
	}
	return nil
}

// Write beside the destination. The initial invitation always uses a
// non-replacing move. Replacement requires the setup owner's exact snapshot.
func publishGrant(path string, b []byte, replace bool, check func() bool) error {
	if len(b) > 16384 {
		return rdplink.ErrProfile
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".policy-*")
	if err != nil {
		return rdplink.ErrProfile
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if errors.Join(err, f.Close()) != nil || !check() {
		return rdplink.ErrProfile
	}
	from, err := windows.UTF16PtrFromString(f.Name())
	if err != nil {
		return rdplink.ErrProfile
	}
	to, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return rdplink.ErrProfile
	}
	if replace {
		return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
	}
	return windows.MoveFile(from, to)
}
