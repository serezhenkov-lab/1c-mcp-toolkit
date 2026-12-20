package main

import (
	"encoding/json"
	"slices"
	"time"
)

// All values are diagnostic. Never use an observation to issue, reclaim or
// extend a job. 1C counts UTC milliseconds from 0001-01-01.
const (
	clockInterval  = time.Minute
	clockTTL       = 2 * time.Minute
	clockLimit     = 10 * time.Second
	clockTolerance = 50 * time.Millisecond
)

type clockChallenge struct {
	id        string
	sent      time.Time
	scheduled bool
}

type clockReply struct {
	ID, Session    string
	Client, Server int64
}

type clockSample struct {
	id             string
	received       time.Time
	duration       time.Duration
	client, server object
}

func clockUnknown(reason string) object { return object{"state": "unknown", "reason": reason} }

func clockRange(stamp int64, start, end time.Time) object {
	if stamp <= 0 {
		return clockUnknown("missing_stamp")
	}
	x := time.UnixMilli(stamp + time.Time{}.UnixMilli())
	if x.Year() < 1970 || x.Year() > 9999 {
		return clockUnknown("invalid_stamp")
	}
	// Include timestamp resolution and allowed wall vs monotonic discrepancy.
	lo := x.Sub(end) - clockTolerance
	hi := x.Add(time.Millisecond).Sub(start) + clockTolerance
	if hi < lo || lo < -365*24*time.Hour || hi > 365*24*time.Hour {
		return clockUnknown("invalid_stamp")
	}
	state := "ok"
	if lo > clockLimit || hi < -clockLimit {
		state = "skew"
	} else if lo < -clockLimit || hi > clockLimit {
		state = "uncertain"
	}
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	row := object{"state": state, "min_ms": ms(lo), "max_ms": ms(hi), "offset_ms": ms((lo + hi) / 2), "uncertainty_ms": ms((hi - lo) / 2)}
	if state == "uncertain" {
		row["reason"] = "threshold_overlap"
	}
	return row
}

func clockJump(a, b time.Time) bool {
	return (b.UTC().Sub(a.UTC()) - b.Sub(a)).Abs() > clockTolerance
}

func (q clockChallenge) accept(s formSignal, prior clockSample, now time.Time) clockSample {
	if !slices.Contains(s.Capabilities, "clock_probe") {
		return clockSample{}
	}
	// An echo in a later heartbeat cannot renew the sample.
	if prior.id == q.id {
		return prior
	}
	var raw struct {
		ID, Session    string
		Client, Server json.RawMessage
	}
	if json.Unmarshal(s.Clock, &raw) != nil || raw.ID != q.id || raw.Session != s.Session {
		if q.scheduled && (s.State == "idle" || s.State == "waiting_executor") {
			return clockSample{}
		}
		return prior
	}
	// A damaged stamp for one side must not suppress the other side.
	var reply clockReply
	if json.Unmarshal(raw.Client, &reply.Client) != nil {
		reply.Client = 0
	}
	if json.Unmarshal(raw.Server, &reply.Server) != nil {
		reply.Server = 0
	}
	current := q.measure(reply, now, now.Sub(q.sent))
	if !prior.received.IsZero() && now.Sub(prior.received) < clockTTL {
		// If consecutive intervals do not intersect, require a new sample
		// before interpreting this as a stable offset. Never average a jump.
		current.client = checkContinuity(prior.client, current.client)
		current.server = checkContinuity(prior.server, current.server)
	}
	return current
}

func checkContinuity(previous, current object) object {
	if previous["min_ms"] != nil && current["min_ms"] != nil &&
		(previous["max_ms"].(float64) < current["min_ms"].(float64) ||
			current["max_ms"].(float64) < previous["min_ms"].(float64)) {
		return clockUnknown("clock_jump")
	}
	return current
}

// Keep elapsed time independent from UTC so tests can model a wall clock step.
func (q clockChallenge) measure(reply clockReply, now time.Time, d time.Duration) clockSample {
	sample := clockSample{id: q.id, received: now, duration: d}
	switch {
	// A rotated challenge is still accepted on its last scan. Account for
	// the scan itself, and reject measurements outside the presence window.
	case d < 0 || d >= presenceTTL:
		sample.client = clockUnknown("probe_timeout")
		sample.server = clockUnknown("probe_timeout")
	case (now.UTC().Sub(q.sent.UTC()) - d).Abs() > clockTolerance:
		sample.client = clockUnknown("clock_jump")
		sample.server = clockUnknown("clock_jump")
	default:
		sample.client = clockRange(reply.Client, q.sent, now)
		sample.server = clockRange(reply.Server, q.sent, now)
	}
	return sample
}

func (f formObservation) clockStatus(now time.Time) object {
	c := f.measurement
	row := object{"ttl_seconds": clockTTL.Seconds(), "threshold_ms": clockLimit.Milliseconds(), "age_seconds": nil, "round_trip_ms": nil}
	reason := ""
	if !c.received.IsZero() {
		row["age_seconds"] = max(now.Sub(c.received), 0).Seconds()
		row["round_trip_ms"] = float64(c.duration) / float64(time.Millisecond)
	}
	switch {
	case !slices.Contains(f.Capabilities, "clock_probe"):
		reason = "not_advertised"
	case c.received.IsZero():
		reason = "no_response"
	case now.Sub(c.received) >= clockTTL || !f.fresh(now):
		reason = "stale"
	case now.Before(c.received) || clockJump(c.received, now):
		reason = "clock_jump"
	}
	if reason != "" {
		row["client"], row["server"] = clockUnknown(reason), clockUnknown(reason)
	} else {
		row["client"], row["server"] = c.client, c.server
	}
	return row
}
