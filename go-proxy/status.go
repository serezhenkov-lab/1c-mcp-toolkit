package main

import "time"

func (l *lane) remaining(id string) int64 {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	j := l.findLocked(id)
	if j == nil {
		return 0
	}
	if j.journal != nil {
		return 86400000
	}
	return max(int64(0), time.Until(j.deadline).Milliseconds())
}
func (l *lane) status() object {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.statusLocked()
}

func (l *lane) statusLocked() object {
	r := object{"version": 1, "channel": l.name, "last_seen_at": nil, "last_seen_seconds_ago": nil, "readiness": "unknown", "connection": nil,
		"queued_count": 0, "oldest_queued_seconds": nil, "awaiting_result_count": 0, "oldest_awaiting_result_seconds": nil}
	if !l.lastSeen.IsZero() {
		r["last_seen_at"] = l.lastSeen.UTC()
		r["last_seen_seconds_ago"] = time.Since(l.lastSeen).Seconds()
	}
	if !l.observed.IsZero() && time.Since(l.observed) < time.Minute {
		r["readiness"] = "ready"
		r["connection"] = l.connection
	} else if !l.lastSeen.IsZero() && time.Since(l.lastSeen) >= time.Minute {
		r["readiness"] = "disconnected"
	}
	if l.fileChannel {
		return l.fileStatusLocked(r)
	}
	r["queued_count"] = len(l.diag.waiters)
	if l.active != nil {
		if l.active.dispatched {
			r["awaiting_result_count"] = 1
		} else {
			r["queued_count"] = len(l.diag.waiters) + 1
		}
	}
	return r
}
