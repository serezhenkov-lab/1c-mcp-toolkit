package main

import (
	"path/filepath"
	"strconv"
	"time"
)

func resetAction() channelAction {
	return channelAction{startLocked: startReset,
		dvcVersionLocked: func(r *dvcRoute) (string, bool) {
			return strconv.FormatUint(r.revision, 10), r.active != nil && !r.resetting
		},
		dvcResetLocked: func(r *dvcRoute) bool {
			if r.active == nil || r.resetting {
				return false
			}
			r.resetting = true
			r.ready = false
			r.reason = "stopping"
			r.stage = "stopping"
			r.revision++
			// Close just this generation. release() reconciles its pending delivery;
			// attach cannot accept a new binding until release has finished.
			go r.active.w.pipe.Close()
			return true
		}}
}

// Called with owner and mutex held. The continuation keeps owner only.
func startReset(l *lane, _ string) func() string {
	if l.resetting || l.fileChannel && (l.files == nil || l.directory == "") {
		return nil
	}
	l.resetting = true
	l.epoch++
	l.endFileDebugLocked()
	l.lastReset = "resetting"
	l.gateLocked(true, l.restricted)
	close(l.changed)
	l.changed = make(chan struct{})
	l.restartSent = false
	if !l.fileChannel {
		l.dropHTTPDebugLocked()
		l.lastSeen = time.Time{}
		l.observed = time.Time{}
		l.connection = nil
		l.httpDetails = formDetails{}
		l.httpReport = formReport{}
		for _, f := range l.registration.forms {
			f.release()
		}
		clear(l.registration.forms)
		l.publishLocked(false)
	}
	return func() string {
		outcome := "reset"
		if l.fileChannel {
			root := filepath.Dir(filepath.Dir(l.directory))
			if err := l.updateDiagnostics(l.files, l.cycle(root, l.files)); err != nil {
				outcome = "verification_required"
			}
		}
		l.mutex.Lock()
		for _, cmd := range []*job{l.control, l.active} {
			if cmd == nil {
				continue
			}
			result := failure("cancelled_before_dispatch")
			result["started"] = false
			result["command_id"] = cmd.id
			if cmd.dispatched {
				result = failure("delivery_unknown")
				result["command_id"] = cmd.id
				result["lifecycle_outcome"] = "unknown"
				if outcome == "reset" {
					outcome = "reset_unknown"
				}
			}
			if cmd.journal != nil {
				var err error
				if cmd.dispatched {
					err = cmd.journal.abandon(cmd.id, "delivery_unknown")
				} else {
					_, err = cmd.journal.db.Exec("UPDATE operations SET state='failed',error_code='not_dispatched',reserve_bytes=0,updated=unixepoch('subsec') WHERE id=? AND state='queued'", cmd.id)
				}
				if err != nil {
					outcome = "verification_required"
				}
			}
			cmd.done <- result
			l.removeLocked(cmd)
		}
		if !l.fileChannel {
			l.gateLocked(outcome == "verification_required", "")
			l.available.Store(false)
		} else if l.blocked || l.restricted != "" {
			outcome = "verification_required"
		}
		l.resetting = false
		l.lastReset = outcome
		l.mutex.Unlock()
		return outcome
	}
}
