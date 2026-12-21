package main

import (
	"maps"
	"time"
)

// Both the history writer and HTTP readers use the same immutable snapshot.
// Only the registry publishes updates, while holding its mutex.
func (h *callHistory) allowed() map[string]channelInfo {
	if current := h.extra.Load(); current != nil {
		return *current
	}
	return h.scope
}

func (m *proxyMonitor) visible() map[string]channelInfo {
	if m.history != nil && m.history.extra.Load() != nil {
		return m.history.allowed()
	}
	return m.channels
}

func (m *proxyMonitor) includeChannel(name string, file bool) {
	if _, ok := m.visible()[name]; ok || m.explicitScope {
		return
	}
	scope := maps.Clone(m.visible())
	kind := "http"
	if file {
		kind = "file"
	}
	scope[name] = (channelInfo{Connection: kind}).withLabel(m.labels[name])
	m.history.extra.Store(&scope)
}

func (l *lane) describeRegistration(row object, now time.Time) bool {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	c := &l.registration
	if !c.available(now) {
		return false
	}
	if c.database != "" {
		row["database_id"] = c.database
	}
	if kind := l.registrationLocked(); kind != "unregistered" {
		row["registration"] = kind
		row["dynamic"] = c.dynamic
	}
	info, _ := row["info"].(channelInfo)
	if l.fileChannel && info.Connection == "http" {
		info.Connection = "file"
		row["info"] = info
	}
	if l.fileChannel {
		count := 0
		var latest time.Time
		for _, f := range l.formsLocked() {
			if f.fresh(now) {
				count++
				if f.seen.After(latest) {
					latest = f.seen
					row["epf"] = f.Build
				}
			}
		}
		if count > 0 || len(l.formsLocked()) > 0 || c.database != "" {
			row["session_count"] = count
		}
		if count == 0 && len(l.formsLocked()) > 0 {
			row["signal"] = "stale"
		}
		if count > 0 {
			row["lastSeen"] = latest.UTC()
			row["signal"] = "contact"
		}
		if count > 1 {
			row["signal"] = "duplicate"
		}
	} else if c.database != "" {
		count := 0
		for _, f := range c.forms {
			if now.Sub(f.seen) < registrationTTL {
				count++
			}
		}
		row["session_count"] = count
		if count > 1 {
			row["signal"] = "duplicate"
		} else if count == 0 {
			row["signal"] = "stale"
		}
	}
	return true
}

// Keep the detail view independent of the MCP allowlist. Do not copy
// connection names, command fields, or raw reports to the web API.
func (l *lane) monitorForms(now time.Time) []object {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	status := object{}
	l.addPresenceLocked(status, now, true)
	forms := status["instances"].([]object)
	for _, f := range forms {
		delete(f, "connection")
		if id, ok := f["instance"].(string); ok && canonical(id) {
			f["instance"] = id[:8]
		} else {
			delete(f, "instance")
		}
	}
	return forms
}
