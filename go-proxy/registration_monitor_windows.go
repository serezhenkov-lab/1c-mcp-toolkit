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
	if _, ok := m.visible()[name]; ok {
		return
	}
	scope := maps.Clone(m.visible())
	kind := "http"
	if file {
		kind = "file"
	}
	scope[name] = channelInfo{Connection: kind}
	m.history.extra.Store(&scope)
}

func (l *lane) describeRegistration(row object, now time.Time) bool {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	c := &l.registration
	if c.database == "" {
		return true
	}
	if !c.available(now) {
		return false
	}
	row["database_id"], row["dynamic"] = c.database, c.dynamic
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
		row["session_count"] = count
		if count > 0 {
			row["lastSeen"] = latest.UTC()
			row["signal"] = "contact"
		}
		if count > 1 {
			row["signal"] = "duplicate"
		}
	} else {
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
