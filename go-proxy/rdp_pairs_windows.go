package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/windows"

	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdplink"
)

var errPairStore = errors.New("pair_store_unavailable")
var errRevokePending = errors.New("pair_revocation_not_saved")
var errPairBusy = errors.New("pair_still_in_use")

// The ledger exclusively locks the owner profile for the hub lifetime.
// Serialize writers separately from publishing immutable routing snapshots.
// No reader holds a map lock across disk I/O, a network call or a session wait.
type agentPairStore struct {
	writer   sync.Mutex
	snapshot sync.RWMutex
	disk     pairIndex
	checksum string
	blocked  map[string]pairRecord
}

type pairIndex struct {
	Version    int
	Owner      string
	Generation uint64
	Entries    map[string]pairRecord
	Pending    *pairRecord
}

// No token, certificate or mutable capability list belongs in this index.
// Legacy grants come from the original settings only. A tombstone wins even
// if somebody restores an old peer file and an old config.json.
type pairRecord struct {
	Name        string
	Fingerprint string
	TokenDigest string
	Revoked     bool
	Upgraded    bool `json:",omitempty"`
}

func (h *agentHub) routes() map[string]*agentTerminal {
	h.pairs.snapshot.RLock()
	defer h.pairs.snapshot.RUnlock()
	return h.terminals
}

func (h *agentHub) publishPair(name string, t *agentTerminal) {
	routes := maps.Clone(h.routes())
	if t == nil {
		delete(routes, name)
	} else {
		routes[name] = t
	}
	h.pairs.snapshot.Lock()
	h.terminals = routes
	h.pairs.snapshot.Unlock()
}

func (h *agentHub) paired(name string, terminalDER []byte) bool {
	t := h.routes()[name]
	return t != nil && t.managed != nil && t.peer.Fingerprint == rdplink.Fingerprint(terminalDER) && t.authorized()
}

func (h *agentHub) indexPath() string { return filepath.Join(h.profile.Dir, "terminal-pairs.json") }

func (h *agentHub) revokingPath() string {
	return filepath.Join(h.profile.Dir, "terminal-revoking.json")
}

// Only for the local owner. Viewers and MCP never see blocked targets.
func (h *agentHub) pendingRevocations() []string {
	h.pairs.writer.Lock()
	defer h.pairs.writer.Unlock()
	return slices.Sorted(maps.Keys(h.pairs.blocked))
}

const pairIndexLimit = 1 << 20

func readPairIndex(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Size() < 2 || fi.Size() > pairIndexLimit {
		return nil, errPairStore
	}
	return readBytes(path, pairIndexLimit)
}

func (h *agentHub) savePairs(next pairIndex) error {
	store := &h.pairs
	next.Generation++
	if next.Generation == 0 {
		return errPairStore
	}
	data, err := json.Marshal(next)
	if err != nil || len(data) > pairIndexLimit {
		return errPairStore
	}
	path := h.indexPath()
	f, err := os.CreateTemp(h.profile.Dir, ".pairs-*.tmp")
	if err != nil {
		return errPairStore
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errPairStore
	}
	src, e1 := windows.UTF16PtrFromString(f.Name())
	dst, e2 := windows.UTF16PtrFromString(path)
	old, e3 := readPairIndex(path)
	if e1 != nil || e2 != nil || e3 != nil || digest(old) != store.checksum ||
		windows.MoveFileEx(src, dst, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH) != nil {
		return errPairStore
	}
	store.disk, store.checksum = next, digest(data)
	return nil
}

func (h *agentHub) loadPairs() error {
	data, err := readPairIndex(h.indexPath())
	if err != nil {
		return errPairStore
	}
	owner := rdplink.Fingerprint(h.profile.DER())
	idx := pairIndex{Version: 1, Owner: owner, Entries: map[string]pairRecord{}}
	if data != nil {
		idx = pairIndex{}
		if rdplink.Decode(data, &idx) != nil || idx.Version != 1 || idx.Owner != owner || idx.Generation == 0 || idx.Entries == nil {
			return errPairStore
		}
	}
	h.pairs.disk, h.pairs.checksum, h.pairs.blocked = idx, digest(data), map[string]pairRecord{}
	// Finish durable revoke intents before reading even the legacy allowlist.
	pending, err := readPairIndex(h.revokingPath())
	if err != nil {
		return errPairStore
	}
	if pending != nil {
		var intent struct {
			Owner   string
			Blocked map[string]pairRecord
		}
		if rdplink.Decode(pending, &intent) != nil || intent.Owner != owner || len(intent.Blocked) == 0 || len(intent.Blocked) > 32 {
			return errPairStore
		}
		idx.Entries = maps.Clone(idx.Entries)
		for name, r := range intent.Blocked {
			key := strings.ToLower(name)
			if name != r.Name || !rdplink.ValidName.MatchString(name) || !r.Revoked || r.Upgraded || !databaseID.MatchString(r.Fingerprint) || !databaseID.MatchString(r.TokenDigest) {
				return errPairStore
			}
			if old, ok := idx.Entries[key]; ok && (old.Fingerprint != r.Fingerprint || old.TokenDigest != r.TokenDigest) {
				return errPairStore
			}
			idx.Entries[key] = r
		}
		if h.savePairs(idx) != nil {
			return errRevokePending
		}
	}
	seen := map[string]bool{}
	for key, r := range idx.Entries {
		if !rdplink.ValidName.MatchString(r.Name) || strings.ToLower(r.Name) != key || !databaseID.MatchString(r.Fingerprint) ||
			!databaseID.MatchString(r.TokenDigest) || r.Upgraded && r.Revoked || seen[r.Fingerprint] {
			return errPairStore
		}
		seen[r.Fingerprint] = true
	}
	if q := idx.Pending; q != nil {
		if !rdplink.ValidName.MatchString(q.Name) || !databaseID.MatchString(q.Fingerprint) || q.TokenDigest != "" ||
			q.Revoked || q.Upgraded || seen[q.Fingerprint] || idx.Entries[strings.ToLower(q.Name)].Name != "" {
			return errPairStore
		}
		// An interrupted creation never becomes a grant on restart. Only
		// discard a matching newly staged credential, never an existing one.
		if err := h.abortAddition(); err != nil {
			return err
		}
	}
	for name, opt := range h.cfg.AgentTerminals {
		key := strings.ToLower(name)
		if r, ok := idx.Entries[key]; ok {
			if r.Revoked || r.Upgraded && r.Name == name && opt.ConfirmedPair == "" {
				continue
			}
			return rdplink.ErrDenied
		}
		peer, err := h.profile.Peer(name)
		// A confirmed grant can originate only from the managed index.
		if err != nil || opt.Access.ConfirmedPair != "" || seen[key] || seen[peer.Fingerprint] {
			return rdplink.ErrDenied
		}
		seen[key], seen[peer.Fingerprint] = true, true
		t, err := h.newTerminal(name, peer, opt)
		if err != nil {
			return err
		}
		h.terminals[name] = t
	}
	for _, r := range idx.Entries {
		if r.Revoked {
			if h.forgetRevoked(r) != nil {
				h.pairs.blocked[r.Name] = r
			}
			continue
		}
		peer, err := h.profile.Peer(r.Name)
		if err != nil || peer.Fingerprint != r.Fingerprint || digest([]byte(peer.Token)) != r.TokenDigest || len(h.terminals) >= 32 {
			return errPairStore
		}
		var t *agentTerminal
		if r.Upgraded {
			t, err = h.newUpgradedTerminal(peer)
		} else {
			t, err = h.newManagedTerminal(peer)
		}
		if err != nil {
			return err
		}
		h.terminals[r.Name] = t
	}
	if pending != nil && len(h.pairs.blocked) == 0 {
		_ = os.Remove(h.revokingPath())
	}
	return nil
}

func (h *agentHub) newManagedTerminal(peer *rdplink.Peer) (*agentTerminal, error) {
	return h.confirmedTerminal(peer, agentOptions{})
}

// Only the launch settings explicitly delegated to this particular pair
// survive. Its old folders, per-method grants and test options do not.
func (h *agentHub) newUpgradedTerminal(peer *rdplink.Peer) (*agentTerminal, error) {
	previous, ok := h.cfg.AgentTerminals[peer.Name]
	if rdpenv.Dev || !ok || previous.ConfirmedPair != "" {
		return nil, rdplink.ErrDenied
	}
	return h.confirmedTerminal(peer, agentOptions{
		Projects: maps.Clone(previous.Projects), Probes: maps.Clone(previous.Probes),
		SecretNames: slices.Clone(previous.SecretNames), WindowsLogin: previous.WindowsLogin,
	})
}

func (h *agentHub) confirmedTerminal(peer *rdplink.Peer, opt agentOptions) (*agentTerminal, error) {
	access, roots, err := rdplink.ConfirmedAccess(peer)
	if err != nil {
		return nil, err
	}
	opt.Access, opt.Roots = access, roots
	t, err := h.newTerminal(peer.Name, peer, opt)
	if err != nil {
		return nil, err
	}
	t.managed = &opt
	return t, nil
}

// The local owner confirms one existing identity on the PC. A matching
// bundle is still required in the terminal's authenticated TLS handshake.
// No trust file, operation, token or main configuration is rewritten.
func (h *agentHub) upgradePair(name, fingerprint string) error {
	h.life.RLock()
	defer h.life.RUnlock()
	h.pairs.writer.Lock()
	defer h.pairs.writer.Unlock()
	old := h.routes()[name]
	key := strings.ToLower(name)
	next := h.pairs.disk
	if rdpenv.Dev || old == nil || old.managed != nil || old.peer.Fingerprint != fingerprint || !old.authorized() ||
		len(h.pairs.blocked) != 0 || next.Pending != nil || next.Entries[key].Name != "" {
		return rdplink.ErrDenied
	}
	if !old.calls.TryLock() {
		return errPairBusy
	}
	defer old.calls.Unlock()
	// accept checks authorized() under this same lock before attaching a
	// session. A handshake already in flight cannot enter the new scope.
	old.mu.Lock()
	defer old.mu.Unlock()
	if len(old.sessions) != 0 {
		return errPairBusy
	}
	for _, job := range old.jobs {
		if job.busy {
			return errPairBusy
		}
	}
	pending, err := h.ledger.Pending(old.peer.PairID())
	if err != nil {
		return errPairStore
	}
	if len(pending) != 0 {
		return errPairBusy
	}
	t, err := h.newUpgradedTerminal(old.peer)
	if err != nil {
		return err
	}
	next.Entries = maps.Clone(next.Entries)
	next.Entries[key] = pairRecord{Name: name, Fingerprint: fingerprint, TokenDigest: digest([]byte(old.peer.Token)), Upgraded: true}
	if !old.authorized() || h.savePairs(next) != nil {
		t.files.Close()
		return errPairStore
	}
	h.publishPair(name, t)
	old.files.Close()
	return nil
}

// Never remove a credential another owner action might have substituted.
// Delete the matching old token too, so even an older binary cannot reuse
// a revoked legacy grant through its original settings.
func (h *agentHub) forgetRevoked(r pairRecord) error {
	if p, err := h.profile.Peer(r.Name); err == nil && p.Fingerprint == r.Fingerprint && digest([]byte(p.Token)) == r.TokenDigest {
		return h.profile.Revoke(r.Name)
	}
	return nil
}

func (h *agentHub) abortAddition() error {
	next := h.pairs.disk
	p := next.Pending
	if p == nil {
		return nil
	}
	if peer, err := h.profile.Peer(p.Name); err == nil && peer.Fingerprint == p.Fingerprint {
		if h.profile.Revoke(p.Name) != nil {
			return errPairStore
		}
	}
	next.Pending = nil
	return h.savePairs(next)
}

// Called only after mutual confirmation, never from a terminal MCP request.
func (h *agentHub) addPair(name string, terminalDER []byte) error {
	h.life.RLock()
	defer h.life.RUnlock()
	h.pairs.writer.Lock()
	defer h.pairs.writer.Unlock()
	routes := h.routes()
	if !h.configIntact() || !rdplink.ValidName.MatchString(name) || len(routes) >= 32 ||
		len(h.pairs.blocked) > 0 || h.pairs.disk.Pending != nil {
		return rdplink.ErrDenied
	}
	fp := rdplink.Fingerprint(terminalDER)
	for alias, t := range routes {
		if strings.EqualFold(name, alias) || fp == t.peer.Fingerprint {
			return rdplink.ErrDenied
		}
	}
	for _, r := range h.pairs.disk.Entries {
		if strings.EqualFold(name, r.Name) || fp == r.Fingerprint {
			return rdplink.ErrDenied
		}
	}
	if _, err := os.Lstat(filepath.Join(h.profile.Dir, "peer-"+name+".json")); !errors.Is(err, os.ErrNotExist) {
		return rdplink.ErrDenied
	}
	next := h.pairs.disk
	next.Pending = &pairRecord{Name: name, Fingerprint: fp}
	if h.savePairs(next) != nil {
		return errPairStore
	}
	defer func() {
		if h.pairs.disk.Pending != nil {
			_ = h.abortAddition()
		}
	}()
	if err := h.profile.Trust(name, base64.StdEncoding.EncodeToString(terminalDER), fp); err != nil {
		return rdplink.ErrDenied
	}
	peer, err := h.profile.Peer(name)
	if err != nil || peer.Fingerprint != fp {
		return rdplink.ErrDenied
	}
	t, err := h.newManagedTerminal(peer)
	if err != nil {
		return err
	}
	next = h.pairs.disk
	next.Entries = maps.Clone(next.Entries)
	next.Entries[strings.ToLower(name)] = pairRecord{Name: name, Fingerprint: fp, TokenDigest: digest([]byte(peer.Token))}
	next.Pending = nil
	if !h.configIntact() || !peer.Trusted() || h.savePairs(next) != nil {
		t.files.Close()
		return errPairStore
	}
	h.publishPair(name, t)
	return nil
}

func (h *agentHub) revokePair(name string) error {
	h.life.RLock()
	defer h.life.RUnlock()
	var retired *agentTerminal
	defer func() {
		if retired == nil {
			return
		}
		retired.mu.Lock()
		sessions := maps.Clone(retired.sessions)
		retired.mu.Unlock()
		for _, s := range sessions {
			s.link.Close()
		}
		retired.files.Close()
	}()
	h.pairs.writer.Lock()
	defer h.pairs.writer.Unlock()
	if h.ctx.Err() != nil {
		return rdplink.ErrDenied
	}
	t := h.routes()[name]
	if t != nil {
		// Deny subsequent commands, next chunks and stale TLS handshakes
		// before closing sessions. Never wait for unrelated terminal jobs.
		h.publishPair(name, nil)
		retired = t
		h.pairs.blocked[name] = pairRecord{Name: name, Fingerprint: t.peer.Fingerprint, TokenDigest: digest([]byte(t.peer.Token)), Revoked: true}
	}
	if _, ok := h.pairs.blocked[name]; !ok {
		return rdplink.ErrDenied
	}
	next := h.pairs.disk
	next.Entries = maps.Clone(next.Entries)
	// A sharing violation can prevent replacement of the index. Record
	// intent separately so a restart can still complete the revocation.
	_ = publish(h.revokingPath(), object{"Owner": next.Owner, "Blocked": h.pairs.blocked})
	for alias, blocked := range h.pairs.blocked {
		next.Entries[strings.ToLower(alias)] = blocked
	}
	if h.savePairs(next) != nil {
		return errRevokePending
	}
	for alias, blocked := range h.pairs.blocked {
		if h.forgetRevoked(blocked) == nil {
			delete(h.pairs.blocked, alias)
		}
	}
	if len(h.pairs.blocked) > 0 {
		return errRevokePending
	}
	_ = os.Remove(h.revokingPath())
	return nil
}
