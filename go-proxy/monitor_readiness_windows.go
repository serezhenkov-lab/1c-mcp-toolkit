package main

import "time"

// A transport heartbeat and an executor signal are separate observations.
// A fresh signal says nothing about an available slot or journal capacity.
func formContact(at, now time.Time, ttl time.Duration) object {
	v := object{"state": "unknown", "observed_at": nil, "ttl_seconds": ttl.Seconds()}
	if !at.IsZero() && !at.After(now) {
		v["observed_at"] = at.UTC()
		v["state"] = "stale"
		if now.Sub(at) < ttl {
			v["state"] = "fresh"
		}
	}
	return v
}

// Caller holds lane.mutex. No I/O and no lock on the execution journal.
func (l *lane) readinessLocked(row object, now time.Time) {
	var form time.Time
	ttl := registrationTTL
	switch {
	case l.fileChannel:
		ttl = presenceTTL
		for _, f := range l.visibleFormsLocked() {
			if f.seen.After(form) {
				form = f.seen
			}
		}
	case l.registration.database != "":
		for _, f := range l.registration.forms {
			if f.seen.After(form) {
				form = f.seen
			}
		}
	case l.host == nil && !l.hostReleased:
		form = l.lastSeen
	}
	signal := formContact(form, now, ttl)
	row["form_contact"] = signal
	contact := l.lastSeen
	if form.After(contact) {
		contact = form
	}
	row["transport_contact"] = formContact(contact, now, ttl)
	reason := l.dispatchReadinessLocked(now)
	if l.registration.database != "" {
		if l.pendingHTTP != "" && (l.findLocked(l.pendingHTTP) == nil || signal["state"] != "fresh") {
			reason = "reconciliation_required"
		} else if reason == "" && signal["state"] != "fresh" {
			reason = "consumer_unavailable"
		}
	}
	row["can_dispatch"], row["dispatch_reason"] = reason == "", reason
}

// DVC Ready and Pong come from the native worker even if 1C is blocked.
// Only a signal from this session's executor proves a contact with the form.
func (r *dvcRoute) readinessLocked(row object, now time.Time) {
	var form time.Time
	// Report protocol support, never claim that a dbgs target is live.
	// Only debug_status may probe it with the caller's authority.
	if r.h != nil {
		if _, configured := r.h.debugConfig[r.name]; configured {
			row["debug_relay"] = "not_negotiated"
			if s := r.active; s != nil && s.formServer != nil && s.debug != nil && !r.resetting {
				row["debug_relay"] = "negotiated"
				row["debug_profiles"] = s.debug.profiles != nil
			}
		}
	}
	if r.active != nil {
		form = r.active.formSeen
	}
	row["form_contact"] = formContact(form, now, registrationTTL)
	row["transport_contact"] = formContact(r.seen, now, registrationTTL)
	row["dispatch_reason"] = r.reason
	// Ready describes the transport. Admission may already be occupied by
	// a request waiting for its journal lookup, before any wire activity.
	if r.ready && r.occupied.Load() {
		row["can_dispatch"], row["reason"], row["dispatch_reason"] = false, "channel_busy", "channel_busy"
		if _, detailed := row["stage"]; detailed {
			row["stage"], row["action"] = "queued", "wait_for_result"
		}
	}
}

// Read the background sample only. It can describe the last measurement,
// never a reservation for the next command.
func journalView(j *journal, now time.Time) object {
	report := j.report()
	view := object{"state": report["state"], "freshness": "unknown"}
	if at, ok := report["sampled_at"].(int64); ok && at > 0 {
		view["sampled_at"] = time.Unix(at, 0).UTC()
		if age := now.Unix() - at; age >= 0 && age < 60 {
			view["freshness"] = "fresh"
		} else {
			view["freshness"] = "stale"
		}
	}
	for _, key := range []string{"reason", "keys", "key_limit", "active", "active_limit",
		"payload_bytes", "payload_limit_bytes", "reserved_bytes", "reserved_limit_bytes",
		"read_limit_per_channel", "read_bytes_per_channel", "page_size", "free_pages", "used_bytes", "max_pages", "reserve_bytes"} {
		if v, ok := report[key]; ok {
			view[key] = v
		}
	}
	return view
}

// The execution journals span channels. Do not project their global counters
// to a channel allowlist, even if it currently contains every active route.
func (m *proxyMonitor) addJournalViews(out object, rows []object, now time.Time) {
	if m.explicitScope {
		return
	}
	views := object{}
	for name, j := range map[string]*journal{"main": m.mainJournal, "rdp": m.rdpJournal} {
		if j != nil {
			views[name] = journalView(j, now)
		}
	}
	if len(views) == 0 {
		return
	}
	out["journals"] = views
	for _, row := range rows {
		if row["signal"] == "obsolete" {
			continue
		}
		key := "main"
		if row["transport"] == "rdp_dvc" {
			key = "rdp"
		}
		v, _ := views[key].(object)
		if v["freshness"] == "fresh" && v["state"] == "full" {
			row["journal_limit"] = v["reason"]
		}
	}
}
