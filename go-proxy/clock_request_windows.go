package main

import (
	"context"
	"slices"
	"time"
)

// The presence worker is the only publisher of probe.json. Callers share
// a single challenge and never take the command slot or the disk lock.
type clockRequest struct {
	dir, instance, challenge string
	until                    time.Time
	done                     chan struct{}
	waiters                  int
	result                   object
}

func (l *lane) clockTargetLocked(now time.Time) (string, string) {
	if !l.fileChannel || l.retired || l.host != nil || l.hostReleased {
		return "", "tool_unavailable"
	}
	var target formObservation
	for _, f := range l.formsLocked() {
		if !f.fresh(now) {
			continue
		}
		if target.Instance != "" {
			return "", "duplicate_instances"
		}
		target = f
	}
	if target.Instance == "" {
		return "", "no_fresh_instance"
	}
	if !slices.Contains(target.Capabilities, "clock_probe") {
		return "", "capability_not_advertised"
	}
	if target.State != "idle" && target.State != "waiting_executor" {
		return "", "instance_busy"
	}
	return target.Instance, ""
}

func (l *lane) finishClockLocked(result object) {
	r := l.clockRequest
	l.clockRequest = nil
	r.result = result
	close(r.done)
}

func (l *lane) pendingClockLocked(now time.Time) *clockRequest {
	r := l.clockRequest
	if r == nil {
		return nil
	}
	id, reason := l.clockTargetLocked(now)
	switch {
	case !now.Before(r.until):
		reason = "clock_probe_timeout"
	case l.directory != r.dir:
		reason = "clock_session_changed"
	case reason == "" && id != r.instance:
		reason = "clock_instance_changed"
	}
	if reason != "" {
		l.finishClockLocked(failure(reason))
		return nil
	}
	return r
}

func (l *lane) requestClock(ctx context.Context) object {
	l.mutex.Lock()
	now := time.Now()
	if ctx.Err() != nil {
		l.mutex.Unlock()
		return failure("clock_probe_cancelled")
	}
	r := l.pendingClockLocked(now)
	if r == nil {
		id, reason := l.clockTargetLocked(now)
		if reason != "" {
			l.mutex.Unlock()
			return failure(reason)
		}
		r = &clockRequest{dir: l.directory, instance: id, until: now.Add(presenceTTL), done: make(chan struct{})}
		l.clockRequest = r
	}
	r.waiters++
	l.mutex.Unlock()
	timer := time.NewTimer(time.Until(r.until))
	defer timer.Stop()
	defer func() {
		l.mutex.Lock()
		defer l.mutex.Unlock()
		r.waiters--
		if r.waiters == 0 && l.clockRequest == r {
			l.clockRequest = nil
		}
	}()
	select {
	case <-ctx.Done():
		return failure("clock_probe_cancelled")
	case <-timer.C:
		return failure("clock_probe_timeout")
	case <-r.done:
		return r.result
	}
}
