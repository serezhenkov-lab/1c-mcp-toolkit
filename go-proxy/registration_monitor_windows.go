package main

import (
	"maps"
	"slices"
	"time"
)

// Numeric group keys belong to one response only. DVC binding IDs stay private.
func (m *proxyMonitor) groupDatabase(row object, id string, groups map[string]int) {
	if id == "" {
		return
	}
	if groups[id] == 0 {
		groups[id] = len(groups) + 1
	}
	row["database_group"] = groups[id]
	if m.homes != nil {
		if v, ok := m.homes.current.Load(id); ok {
			home := v.(databaseHome)
			row["database_source"] = home.source
			if m.canManage() && !m.explicitScope {
				row["database_generation"] = home.generation
				row["location_id"] = home.location
				if candidate, ok := m.homes.candidates.Load(id); ok {
					row["requested_location_id"] = candidate
				}
			}
		}
	}
	if title := m.databaseLabels[id]; title != "" {
		row["database_label"] = title
	}
}

// Project only the fields needed in the list. No host, IP or raw report.
func addOverview(row object, build string, fields object) {
	for _, key := range []string{"base", "configuration", "release", "epf_version"} {
		value, _ := fields[key].(string)
		if key == "epf_version" {
			value = build
			if value == "" {
				row["unknown_build"] = true
			}
		}
		if value == "" {
			continue
		}
		values, _ := row[key+"s"].([]string)
		index, found := slices.BinarySearch(values, value)
		if !found {
			row[key+"s"] = slices.Insert(values, index, value)
		}
	}
}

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
	if m.explicitScope {
		return
	}
	kind := "http"
	if file {
		kind = "file"
	}
	old := m.visible()[name]
	if old.Connection == kind {
		return
	}
	if old.dvc != nil {
		previous := old
		old = m.configured[name]
		if previous.dvc.linkedLocalJournal() != nil {
			old.linkedKey = previous.historyKey
			old.linkedDVC = previous.dvc
		}
	}
	scope := maps.Clone(m.visible())
	old.Connection = kind
	scope[name] = old.withLabel(m.labels[name])
	m.history.extra.Store(&scope)
}

func (l *lane) describeRegistration(row object, now time.Time) bool {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.describeRegistrationLocked(row, now)
}

func (l *lane) describeRegistrationLocked(row object, now time.Time) bool {
	c := &l.registration
	if l.retired || l.parked || !c.available(now) {
		return false
	}
	l.readinessLocked(row, now)
	if l.lastReset != "" {
		row["reset_result"] = l.lastReset
	}
	if !l.fileChannel && l.active != nil && !l.active.started.IsZero() {
		key := "oldest_queued_seconds"
		if l.active.dispatched {
			key = "oldest_awaiting_result_seconds"
		}
		row[key] = max(int64(0), int64(now.Sub(l.active.started)/time.Second))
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
		forms := l.visibleFormsLocked()
		for _, f := range forms {
			if f.fresh(now) {
				addOverview(row, f.Build, f.monitor.fields)
				count++
				if f.seen.After(latest) {
					latest = f.seen
					row["epf"] = f.Build
				}
			}
		}
		if count > 0 || len(forms) > 0 || c.database != "" {
			row["session_count"] = count
		}
		if count == 0 && (len(forms) > 0 || c.route.owner != nil) {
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
				addOverview(row, f.report.build, f.monitor.fields)
				count++
			}
		}
		row["session_count"] = count
		if count > 1 {
			row["signal"] = "duplicate"
		} else if count == 0 {
			row["signal"] = "stale"
		}
	} else if !l.lastSeen.IsZero() && now.Sub(l.lastSeen) < registrationTTL {
		addOverview(row, l.httpReport.build, l.httpDetails.fields)
	}
	return true
}

// Keep the detail view independent of the MCP allowlist. Do not copy
// raw connection reports or command fields to the web API.
func (l *lane) monitorForms(now time.Time) []object {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.monitorFormsLocked(now)
}

func (l *lane) connectionInfo(row object, now time.Time, key string) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	forms := l.monitorFormsLocked(now)
	row[key] = forms
	for _, form := range forms {
		if form["fresh"] == true {
			return
		}
	}
	if l.lastConnection.fields != nil {
		row["last_connection"] = l.lastConnection.fields
	}
}

func (l *lane) monitorFormsLocked(now time.Time) []object {
	status := object{}
	l.addPresenceLocked(status, now, true)
	forms := status["instances"].([]object)
	l.enrichFormsLocked(forms, now, true)
	return forms
}

func (l *lane) enrichFormsLocked(forms []object, now time.Time, web bool) {
	for _, f := range forms {
		if web {
			delete(f, "connection")
		}
		id, _ := f["instance"].(string)
		var details formDetails
		var seen time.Time
		switch {
		case l.fileChannel:
			form := l.formsLocked()[id]
			details, seen = form.monitor, form.seen
		case l.registration.database != "":
			form := l.registration.forms[id]
			details, seen = form.monitor, form.seen
		default:
			details, seen = l.httpDetails, l.lastSeen
		}
		if !seen.IsZero() {
			f["last_seen_at"] = seen.UTC()
		}
		if f["fresh"] == true {
			registrationTime(f, details.started, now)
			maps.Copy(f, details.fields)
		}
		if !web {
			continue
		}
		if id, ok := f["instance"].(string); ok && canonical(id) {
			f["instance"] = id[:8]
		} else {
			delete(f, "instance")
		}
	}
}
