package main

import (
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/sys/windows"

	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdpproject"
)

// One immutable local Harness selection, never a list of directories supplied by
// an MCP caller. Passwords and the registry are read only for the current call.
type ownerSelection struct {
	handle, dir, record, channel, session, registration, location string
	snapshot                                                      [32]byte
	grant                                                         agentProbe
	route                                                         *dvcRoute
}

func (*ownerSelection) String() string   { return "[local project]" }
func (*ownerSelection) GoString() string { return "[local project]" }

func (p *ownerSelection) read(a agentArgs) (rdpproject.Registry, error) {
	var zero rdpproject.Registry
	if a.Project != p.handle || a.Session != p.session || p.registration != "" && a.Registration != "" && a.Registration != p.registration {
		return zero, rdpproject.ErrMismatch
	}
	r, e := rdpproject.Read(p.dir)
	if e != nil || r.Snapshot() != p.snapshot {
		return zero, rdpproject.ErrUnavailable
	}
	if a.Database != "" {
		d, e := r.Select(a.Database, "")
		if e != nil || d.ID != p.record {
			return zero, rdpproject.ErrChoose
		}
	}
	return r, nil
}

func localProjectDir(dir string) bool {
	if !filepath.IsAbs(dir) || len(filepath.VolumeName(dir)) != 2 || filepath.Clean(dir) != dir {
		return false
	}
	root, err := windows.UTF16PtrFromString(filepath.VolumeName(dir) + "\\")
	if err != nil || windows.GetDriveType(root) != windows.DRIVE_FIXED {
		return false
	}
	return true
}

func (t *agentTerminal) allowProject(dir string) bool {
	if !localProjectDir(dir) {
		return false
	}
	inside := func(base string) bool {
		if base == "" {
			return false
		}
		rel, err := filepath.Rel(base, dir)
		return err == nil && (rel == "." || filepath.IsLocal(rel))
	}
	if inside(t.hub.profile.Dir) || inside(t.hub.profile.Dir+"-Exchange") {
		return false
	}
	for _, other := range t.hub.routes() {
		r := other.options().Roots
		if inside(r.Send) || inside(r.Receive) || inside(r.Logs) {
			return false
		}
	}
	return true
}

func selectedText(v string) bool {
	return len(v) <= 255 && strings.IndexFunc(v, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
	}) < 0
}

// Only default to the thin client when no thick client was found. A version
// mismatch or an ambiguous selection must still be reported to the owner.
func projectClient(selection *rdpproject.Selection, c rdplaunch.Catalog) {
	if selection.Client == "" && selection.Mode != "designer" && !slices.ContainsFunc(c.Platforms, func(p rdplaunch.Platform) bool { return p.Client == "1cv8" }) {
		selection.Client = "1cv8c"
	}
}

// Only capture an already authorized, visible DVC route for the exact
// local project record. A terminal token alone never grants a read.
func (m *proxyMonitor) selectedChannel(t *agentTerminal, s *agentSession, p *ownerSelection) (*dvcRoute, agentProbe, error) {
	probe := agentProbe{Target: p.grant.Target, LoginHash: p.grant.LoginHash}
	if p.channel == "" || p.location == "" || probe.LoginHash == "" {
		return nil, probe, nil
	}
	r := m.visible()[p.channel]
	h := t.hub.dvc
	if h == nil || r.obsolete || r.dvc == nil {
		return nil, probe, nil
	}
	d := r.dvc
	h.router.Lock()
	defer h.router.Unlock()
	key := strings.ToLower(p.channel)
	if h.routes[key] != d || h.removed[key] || h.owners.localActive(p.channel) {
		return nil, probe, rdpproject.ErrMismatch
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.name != p.channel || d.resetting || !d.credentialValid() || !databaseID.MatchString(d.db) || !dvcUUID(d.binding) || !dvcUUID(d.principal) {
		return nil, probe, nil
	}
	if d.active != nil {
		if d.active.plugin != s.tag || d.active.location != p.location {
			return nil, probe, rdpproject.ErrMismatch
		}
	} else {
		// Use the same journal as dvcHub.attach. A stale local record must
		// never substitute for the registry's admitted address.
		j := h.j
		if h.registry != nil {
			j = h.registry.j
		}
		var home string
		if j == nil || j.db == nil || j.db.QueryRow("SELECT location_id FROM database_home WHERE database_id=?", d.db).Scan(&home) != nil || home != p.location {
			return nil, probe, rdpproject.ErrMismatch
		}
	}
	probe.Database, probe.Binding, probe.Principal = d.db, d.binding, d.principal
	return d, probe, nil
}
