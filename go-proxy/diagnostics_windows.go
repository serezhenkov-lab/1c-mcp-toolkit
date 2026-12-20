package main

import (
	"errors"
	"log"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// Only data copied under lane.mutex is visible on the status path. In
// particular, callers never acquire owner, open the exchange or query SQLite.
type fileDiagnostics struct {
	waiters              map[*job]time.Time
	records              []evidence
	generation, revision int64
	reviewed             map[string]bool
	previous             string
	ioSince              time.Time
	reason               string
}

func (l *lane) slowLocked() bool {
	return !l.diag.ioSince.IsZero() && time.Since(l.diag.ioSince) >= time.Second
}
func (l *lane) admissionLocked() (string, string) {
	if l.slowLocked() {
		return "checking", "file_io_pending"
	}
	if l.blocked {
		switch l.diag.reason {
		case "initializing", "executor_busy", "file_evidence_unavailable", "reconciling":
			return "checking", l.diag.reason
		case "":
			return "blocked", "file_channel_blocked"
		default:
			return "blocked", l.diag.reason
		}
	}
	if l.restricted != "" {
		return "read_only", "previous_read_unconfirmed"
	}
	return "open", ""
}

func (l *lane) refused(id, reason string) {
	if l.fileChannel {
		log.Printf("file_decision channel=%s event=refused command_id=%s reason=%s", l.name, id, reason)
	}
}

func fileReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, windows.ERROR_SHARING_VIOLATION):
		return "executor_busy"
	case errors.Is(err, invalid):
		return "inconsistent_file_evidence"
	case errors.Is(err, uncertain):
		return "file_dispatch_unresolved"
	default:
		return "file_evidence_unavailable"
	}
}

func (l *lane) contact(id, stage string) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if j := l.findLocked(id); j != nil && j.stage != stage {
		j.stage = stage
		if stage == "claimed" {
			j.trace.event(callEvent{Stage: stage})
		}
		l.lastSeen = time.Now()
	}
}

func age(t time.Time) float64 { return max(0, time.Since(t).Seconds()) }
func commandInfo(id, tool, sid, stage string, tracked bool, start, deadline time.Time) object {
	r := object{"command_id": id, "tool": tool, "session": sid, "stage": stage, "age_seconds": age(start), "expires_at": deadline.UTC()}
	if tracked {
		r["operation_id"] = id
	}
	return r
}
func (d evidence) info() object {
	until, _ := time.Parse("20060102150405", d.expires)
	return commandInfo(d.id, d.tool, d.sid, d.state, d.tracked, time.Unix(d.created, 0), until)
}

func (l *lane) fileStatusLocked(r object) object {
	mode, reason := l.admissionLocked()
	r["success"], r["transport"], r["admission"] = true, "file", mode
	r["generation"] = l.diag.generation
	r["decision_version"] = l.diag.revision
	r["session"] = nil
	sid := ""
	if l.directory != "" {
		sid = filepath.Base(l.directory)
		r["session"] = sid
	}
	r["active"], r["control"] = nil, nil
	r["queued_count"] = len(l.diag.waiters)
	for _, start := range l.diag.waiters {
		oldest, _ := r["oldest_queued_seconds"].(float64)
		r["oldest_queued_seconds"] = max(oldest, age(start))
	}
	r["awaiting_result_count"] = 0
	issues := []object{}
	recovery := object{"reason": reason, "retry_original": false, "next_action": "none"}
	if mode == "checking" {
		recovery["next_action"] = "wait_for_reconciliation"
	} else if mode == "blocked" {
		recovery["next_action"] = "inspect_evidence"
	}
	for _, d := range l.diag.records {
		if d.pending() && l.findLocked(d.id) == nil {
			r[d.role] = d.info()
		}
		if d.state != "unknown" || d.reviewed && d.reason == "delivery_unknown" {
			continue
		}
		issue := d.info()
		issue["outcome"] = "unknown"
		issue["reason"] = d.reason
		issue["retry_original"] = false
		issues = append(issues, issue)
		if len(issues) == 1 {
			for k, v := range issue {
				recovery[k] = v
			}
			if mode == "read_only" || reason != "file_dispatch_unresolved" {
				recovery["reason"] = reason
			}
			recovery["next_action"] = "verify_previous_execution"
		}
	}
	r["restrictions"] = issues
	for _, role := range []string{"active", "control"} {
		j := l.active
		if role == "control" {
			j = l.control
		}
		if j != nil {
			r[role] = commandInfo(j.id, j.tool, sid, j.stage, j.journal != nil, j.started, j.deadline)
		}
		if c, ok := r[role].(object); ok {
			if c["stage"] != "publishing" {
				r["awaiting_result_count"] = r["awaiting_result_count"].(int) + 1
				oldest, _ := r["oldest_awaiting_result_seconds"].(float64)
				r["oldest_awaiting_result_seconds"] = max(oldest, c["age_seconds"].(float64))
			}
			if recovery["command_id"] == nil {
				for k, v := range c {
					recovery[k] = v
				}
				if reason == "" {
					recovery["reason"] = "command_in_progress"
					recovery["next_action"] = "wait_for_result"
				}
			}
		}
	}
	r["recovery"] = recovery
	// A receipt is evidence of past contact, never proof of current readiness.
	r["readiness"] = "unknown"
	return r
}
