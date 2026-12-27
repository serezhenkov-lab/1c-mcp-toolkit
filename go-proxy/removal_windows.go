package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/windows"
)

// A durable intent contains only identities and digests. No config copy,
// password hash, original request or operation result goes into the journal.
type channelRemoval struct {
	cfg      settings
	j        *journal
	monitor  *proxyMonitor
	registry *channelRegistry
	router   *sync.Mutex
	lanes    map[string]*lane
	servers  map[string]*mcp.Server
	removed  map[string]bool // protected by router
	edit     sync.Mutex
	version  string
}

func openRemoval(cfg settings, j *journal, m *proxyMonitor, router *sync.Mutex, lanes map[string]*lane, servers map[string]*mcp.Server) (*channelRemoval, error) {
	x := &channelRemoval{cfg: cfg, j: j, monitor: m, router: router, lanes: lanes, servers: servers, removed: map[string]bool{}, version: cfg.configDigest}
	_, err := j.db.Exec(channelIdentitySchema + `;CREATE TABLE IF NOT EXISTS channel_removal(id INTEGER PRIMARY KEY CHECK(id=1),name TEXT NOT NULL,path_key TEXT NOT NULL,before_hash TEXT NOT NULL,after_hash TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS removed_channel(name TEXT PRIMARY KEY COLLATE NOCASE);
 CREATE TABLE IF NOT EXISTS channel_binding(name TEXT PRIMARY KEY COLLATE NOCASE, database_id TEXT NOT NULL, file INTEGER NOT NULL, dynamic INTEGER NOT NULL)`)
	if err != nil {
		return nil, err
	}
	var name, key, before, after string
	err = j.db.QueryRow("SELECT name,path_key,before_hash,after_hash FROM channel_removal").Scan(&name, &key, &before, &after)
	if err == nil {
		if key != x.pathKey() || x.version != before && x.version != after {
			return nil, errors.New("channel removal: configuration conflict, verify config and journal before starting")
		}
		if err = x.complete(name, x.version == after); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	rows, err := j.db.Query("SELECT name FROM removed_channel")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		if err = rows.Scan(&name); err != nil {
			return nil, err
		}
		if !slices.Contains(cfg.Channels, name) && cfg.httpChannel != name {
			x.removed[strings.ToLower(name)] = true
		}
	}
	return x, rows.Err()
}
func (x *channelRemoval) pathKey() string {
	path, _ := filepath.Abs(x.cfg.configPath)
	return digest([]byte(strings.ToLower(path)))
}
func (x *channelRemoval) complete(name string, commit bool) error {
	tx, err := x.j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if commit {
		for _, q := range []string{
			"INSERT OR IGNORE INTO retired_session SELECT DISTINCT channel,session FROM file_dispatch WHERE channel=? AND cleaned=1",
			"DELETE FROM channel_binding WHERE name=?",
			"DELETE FROM channel_endpoint WHERE name=?",
			"DELETE FROM file_channel WHERE channel=?",
			"INSERT OR REPLACE INTO removed_channel(name) VALUES(?)",
		} {
			if _, err = tx.Exec(q, name); err != nil {
				return err
			}
		}
	}
	if err = requireTransition(tx.Exec("DELETE FROM channel_removal WHERE name=?", name)); err != nil {
		return err
	}
	return tx.Commit()
}

func (x *channelRemoval) denied(name string, r *http.Request) bool {
	if r.URL.Path == "/ui" || strings.HasPrefix(r.URL.Path, "/ui/") || r.URL.Path == "/health" {
		return false
	}
	x.router.Lock()
	removed := x.removed[strings.ToLower(name)]
	l := x.lanes[name]
	x.router.Unlock()
	if !removed {
		return false
	}
	if l != nil {
		l.mutex.Lock()
		bound := !l.retired && l.registration.dynamic && l.registration.database != "" && l.registration.available(time.Now())
		l.mutex.Unlock()
		if bound {
			return false
		}
	}
	return x.registry == nil || r.URL.Path != "/1c/poll" || !canonical(r.Header.Get("X-Toolkit-Instance"))
}

func (x *channelRemoval) reasonLocked(l *lane) string {
	if l.parked {
		return "connected"
	}
	name := l.name
	c := x.cfg
	if !l.fileChannel || l.registration.dynamic || c.fileOverride || !slices.Contains(c.Channels, name) {
		return "not_configured"
	}
	if _, ok := c.Monitor.Channels[name]; ok {
		return "monitor.channels"
	}
	if slices.Contains(c.DiscoveryChannels, name) {
		return "mcp_discovery_channels"
	}
	if c.localReview || c.debugFile && l.debugger == nil {
		return "service_dependency"
	}
	if d := l.debugger; d != nil {
		if !d.mu.TryLock() {
			return "service_dependency"
		}
		busy := d.session != nil || d.dir != "" || d.timer != nil
		d.mu.Unlock()
		if busy {
			return "service_dependency"
		}
	}
	now := time.Now()
	for _, f := range l.formsLocked() {
		if f.fresh(now) {
			return "connected"
		}
	}
	for _, f := range l.registration.forms {
		if now.Sub(f.seen) < registrationTTL {
			return "connected"
		}
	}
	if l.directory == "" || l.blocked || l.restricted != "" || l.active != nil || l.control != nil || len(l.diag.waiters) > 0 || len(l.slot) > 0 || l.clockRequest != nil || len(l.diag.records) > 0 {
		return "unsettled"
	}
	return ""
}

func (x *channelRemoval) startLocked(l *lane, version string) func() string {
	if x.reasonLocked(l) != "" || !x.edit.TryLock() {
		return nil
	}
	if x.version != version {
		x.edit.Unlock()
		return func() string { return "config_changed" }
	}
	l.retired = true
	return func() string {
		defer x.edit.Unlock()
		outcome := x.remove(l)
		if outcome != "deleted" && outcome != "restart_required" {
			l.mutex.Lock()
			l.retired = false
			l.mutex.Unlock()
		}
		return outcome
	}
}

func (x *channelRemoval) rewrite(name string, raw []byte) ([]byte, error) {
	bom := []byte{0xef, 0xbb, 0xbf}
	data := bytes.TrimPrefix(raw, bom)
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields["channels"] == nil {
		return nil, invalid
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(k.(string))
		if seen[key] {
			return nil, invalid
		}
		seen[key] = true
		var v json.RawMessage
		if err = dec.Decode(&v); err != nil {
			return nil, err
		}
	}
	var names []string
	if json.Unmarshal(fields["channels"], &names) != nil || !slices.Contains(names, name) {
		return nil, invalid
	}
	names = slices.DeleteFunc(names, func(n string) bool { return n == name })
	if len(names) == 0 && x.cfg.implicitDefault {
		return nil, invalid
	}
	fields["channels"], _ = json.Marshal(names)
	for key, rawMap := range fields {
		if !strings.EqualFold(key, "debug_file_aliases") && !strings.EqualFold(key, "debug_file_endpoints") {
			continue
		}
		var entries map[string]json.RawMessage
		if json.Unmarshal(rawMap, &entries) != nil {
			return nil, invalid
		}
		if _, exists := entries[name]; exists {
			delete(entries, name)
			fields[key], _ = json.Marshal(entries)
		}
	}
	// Preserve unknown monitor settings and all unrelated labels verbatim as JSON values.
	if _, labeled := x.cfg.Monitor.Labels[name]; labeled {
		var monitor, labels map[string]json.RawMessage
		if json.Unmarshal(fields["monitor"], &monitor) != nil || json.Unmarshal(monitor["labels"], &labels) != nil || labels[name] == nil {
			return nil, invalid
		}
		delete(labels, name)
		monitor["labels"], _ = json.Marshal(labels)
		fields["monitor"], _ = json.Marshal(monitor)
	}
	out, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return nil, err
	}
	next := defaultSettings()
	if err = json.Unmarshal(out, &next); err != nil {
		return nil, err
	}
	next.httpChannel = x.cfg.httpChannel
	if _, err = monitorChannels(next); err != nil {
		return nil, err
	}
	if bytes.HasPrefix(raw, bom) {
		out = append(bom, out...)
	}
	return append(out, '\n'), nil
}

func (x *channelRemoval) remove(l *lane) string {
	name := l.name
	path := x.cfg.configPath
	raw, err := readBytes(path, 4<<20)
	if err != nil || digest(raw) != x.version || plain(path, false) != nil {
		return "config_changed"
	}
	if info, e := os.Stat(path); e != nil || info.Mode().Perm()&0200 == 0 {
		return "write_denied"
	}
	next, err := x.rewrite(name, raw)
	if err != nil {
		return "config_dependency"
	}
	dir := filepath.Dir(l.directory)
	h, err := exclusive(dir)
	if err != nil {
		return "channel_busy"
	}
	defer windows.CloseHandle(h)
	if actual, e := pointer(dir, name); e != nil || actual != filepath.Base(l.directory) {
		return "channel_busy"
	}
	// A form may have answered the probe after the last presence scan.
	// Refuse a recent or in-progress publication even before it enters memory.
	if !quietPresence(l.directory) {
		return "channel_busy"
	}
	var busy bool
	if err = x.j.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM file_dispatch WHERE channel=? AND (cleaned=0 OR (receipt GLOB 'v1:*' AND ack_reaped=0))) OR EXISTS(SELECT 1 FROM operations WHERE channel=? AND state IN ('queued','running','awaiting_approval'))`, name, name).Scan(&busy); err != nil || busy {
		return "channel_busy"
	}
	l.mutex.Lock()
	reason := x.reasonLocked(l)
	l.mutex.Unlock()
	if reason != "" {
		return "channel_busy"
	}
	after := digest(next)
	if _, err = x.j.db.Exec("INSERT INTO channel_removal VALUES(1,?,?,?,?)", name, x.pathKey(), x.version, after); err != nil {
		return "storage_unavailable"
	}
	if err = replaceSettings(path, raw, next); err != nil {
		current, e := readBytes(path, 4<<20)
		if e != nil || digest(current) != x.version || x.complete(name, false) != nil {
			return "restart_required"
		}
		return "write_denied"
	}
	if x.complete(name, true) != nil {
		return "restart_required"
	}
	x.version = after
	if l.stopFiles != nil {
		l.stopFiles()
	}
	if x.registry != nil {
		x.registry.mu.Lock()
		defer x.registry.mu.Unlock()
		delete(x.registry.bindings, strings.ToLower(name))
		delete(x.registry.configuredFiles, name)
		delete(x.registry.endpoints, strings.ToLower(name))
		x.registry.owners.mu.Lock()
		delete(x.registry.owners.channels, strings.ToLower(name))
		x.registry.owners.mu.Unlock()
	}
	x.router.Lock()
	defer x.router.Unlock()
	x.removed[strings.ToLower(name)] = true
	if x.registry != nil && x.registry.dvc != nil {
		delete(x.registry.dvc.routes, strings.ToLower(name))
	}
	delete(x.lanes, name)
	delete(x.servers, name)
	if x.monitor != nil {
		// Registration and DVC publication use the same registry/router locks.
		x.monitor.labels = maps.Clone(x.monitor.labels)
		delete(x.monitor.labels, name)
		scope := maps.Clone(x.monitor.visible())
		delete(scope, name)
		x.monitor.history.extra.Store(&scope)
	}
	return "deleted"
}

func quietPresence(dir string) bool {
	folder := filepath.Join(dir, "presence")
	if err := plain(folder, true); err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	items, err := os.ReadDir(folder)
	if err != nil {
		return false
	}
	for _, entry := range items {
		id, _, _ := strings.Cut(entry.Name(), ".")
		if !canonical(id) {
			continue
		}
		info, e := entry.Info()
		if e != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) < presenceTTL {
			return false
		}
	}
	return true
}
