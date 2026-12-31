package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	presenceTTL   = 20 * time.Second
	probeInterval = 10 * time.Second
	// RDP publication lag reached 1.8s after rotation, plus a 1s scan tick.
	probeGrace = 4 * time.Second
	maxForms   = 128
)

type formSignal struct {
	JournalAttempt string `json:"journal_attempt"`
	JournalLease   string `json:"journal_lease"`
	JournalStream  string `json:"journal_stream"`
	JournalAck     int64  `json:"journal_ack"`
	DetailsRef     string `json:"details_ref"`
	Enabled        bool
	ApprovalMode   string `json:"approval_mode"`
	firstReport    bool
	monitor        formDetails
	Version        int
	Channel        string
	Session        string
	Instance       string
	State          string
	Build          string
	Probe          string
	Seq            uint64
	Capabilities   []string
	Connection     object
	Clock          json.RawMessage
}

type formObservation struct {
	formSignal
	seen        time.Time // local monotonic clock, never a timestamp from the redirected drive
	measurement clockSample
}

func (f formObservation) fresh(now time.Time) bool {
	return !f.seen.IsZero() && now.Sub(f.seen) < presenceTTL
}

type presenceSnapshot struct {
	session string
	forms   map[string]formObservation
}

// Caller holds lane.mutex. Rotation can precede the next background scan.
func (l *lane) formsLocked() map[string]formObservation {
	if l.directory == "" || filepath.Base(l.directory) != l.presence.session {
		return nil
	}
	return l.presence.forms
}

// Presence files can outlive a registration. Report only observations from
// this lease, but keep raw observations for conservative deletion checks.
func (l *lane) visibleFormsLocked() map[string]formObservation {
	forms := l.formsLocked()
	if l.registration.route.owner == nil {
		return forms
	}
	active := make(map[string]formObservation, len(l.registration.forms))
	for id, f := range l.registration.forms {
		if obs, ok := forms[id]; ok && f.lease != nil && f.lease.current() && !obs.seen.Before(f.monitor.started) {
			active[id] = obs
		}
	}
	return active
}

// One reader per configured file channel. Only immutable snapshots leave this worker.
type presenceReader struct {
	presenceSnapshot
	previousProbe   string
	previousClock   clockChallenge
	probe           string
	sent            time.Time
	cursor          int
	clock           clockChallenge
	lastMeasurement time.Time
}

func (l *lane) observeForms(ctx context.Context) {
	var reader presenceReader
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		l.mutex.Lock()
		dir := l.directory
		req := l.pendingClockLocked(time.Now())
		l.mutex.Unlock()
		if dir == "" {
			continue
		}
		now := time.Now()
		// Keep the previous echo window intact and do not preempt a running probe.
		force := req != nil && req.challenge == "" && now.Sub(reader.lastMeasurement) >= probeInterval && now.Sub(reader.sent) >= probeGrace
		reader.scanWithClock(dir, l.name, now, force)
		snapshot := presenceSnapshot{reader.session, maps.Clone(reader.forms)}
		var target *fileJournalTarget
		var signal formSignal
		l.mutex.Lock()
		if l.directory == dir {
			l.presence = snapshot
			target, signal = l.fileJournalLocked(dir, now)
			for _, form := range snapshot.forms {
				l.lastConnection.remember(form.seen, form.monitor.fields, form.Build)
			}
			if req != nil && l.pendingClockLocked(time.Now()) == req {
				if req.challenge == "" && reader.clock.scheduled && reader.clock.sent.Equal(now) && reader.probe != "" {
					req.challenge = reader.clock.id
				}
				if req.challenge != "" && snapshot.forms[req.instance].measurement.id == req.challenge {
					l.finishClockLocked(l.channelStatusLocked())
				}
			}
		}
		l.mutex.Unlock()
		target.deliver(signal)
	}
}

// A restarted proxy can resume a journal with the very same session UUID.
// Require an echo of our own challenge even then. Never update admission or lastSeen.
func (r *presenceReader) scan(sessionDir, channel string, now time.Time) {
	r.scanWithClock(sessionDir, channel, now, false)
}

func (r *presenceReader) scanWithClock(sessionDir, channel string, now time.Time, force bool) {
	session := filepath.Base(sessionDir)
	if session != r.session {
		*r = presenceReader{presenceSnapshot: presenceSnapshot{session, make(map[string]formObservation)}}
	}
	for id, form := range r.forms {
		if now.Sub(form.seen) >= 5*time.Minute {
			delete(r.forms, id)
		}
	}
	dir := filepath.Dir(sessionDir)
	if plain(dir, true) != nil {
		r.probe = ""
		return
	}
	current, err := pointer(dir, channel)
	if err != nil || current != session {
		r.probe = ""
		return
	}
	folder := filepath.Join(dir, "presence")
	err = plain(folder, true)
	if errors.Is(err, os.ErrNotExist) {
		if err = os.Mkdir(folder, 0700); err == nil {
			err = plain(folder, true)
		}
		r.probe = ""
	}
	if err != nil {
		r.probe = ""
		return
	}
	if force || r.probe == "" || now.Sub(r.sent) >= probeInterval {
		scheduled := force || r.probe == "" || now.Sub(r.lastMeasurement) >= clockInterval
		nextClock := clockChallenge{uuid.NewString(), now, scheduled}
		nextProbe := uuid.NewString()
		var missing []string
		for id, f := range r.forms {
			if f.DetailsRef != "" && f.Build == "" && canonical(id) {
				missing = append(missing, id[:16])
			}
		}
		if err = publish(filepath.Join(folder, "probe.json"), object{"version": 1, "id": nextProbe, "session": session, "channel": channel,
			"clock_id": nextClock.id, "measure_clock": scheduled, "presence_ready": true, "monitor_details": 1,
			"details_cache": true, debugJournalCap: true, "details_request": strings.Join(missing, ",")}); err != nil {
			return
		}
		// A failed replace leaves the published challenge on disk. Rotate only
		// on success so its in-flight echo still gets the original grace window.
		r.previousProbe, r.previousClock = r.probe, r.clock
		r.probe, r.clock, r.sent = nextProbe, nextClock, now
		if scheduled {
			r.lastMeasurement = now
		}
	}
	f, err := os.Open(folder)
	if err != nil {
		r.probe = ""
		return
	}
	defer f.Close()
	names, err := f.Readdirnames(1024)
	if err != nil && !errors.Is(err, io.EOF) {
		r.probe = ""
		return
	}
	// Bound work even in a directory full of abandoned files. Rotate the first
	// candidate so a permanently corrupt record cannot starve the next form.
	until := time.Now().Add(250 * time.Millisecond)
	for i := 0; i < len(names) && time.Now().Before(until); i++ {
		name := names[r.cursor%len(names)]
		r.cursor = (r.cursor + 1) % len(names)
		id, ready := strings.CutSuffix(name, ".json.ready")
		if !ready {
			var ok bool
			id, ok = strings.CutSuffix(name, ".json")
			if !ok {
				continue
			}
		}
		if !canonical(id) {
			continue
		}
		path := filepath.Join(folder, name)
		if ready {
			// Claim a complete signal before validation. The form can immediately
			// post the next sequence without racing the local replace below.
			claimed := filepath.Join(folder, id+".claimed")
			if plain(path, false) != nil || os.Rename(path, claimed) != nil {
				continue
			}
			path = claimed
			defer os.Remove(claimed)
		}
		s, ok := readFormSignal(path)
		if !ok || s.Instance != id || s.Channel != channel || s.Session != session {
			continue
		}
		previous, known := r.forms[id]
		if s.Seq <= previous.Seq || (!known && len(r.forms) >= maxForms) {
			continue
		}
		q := r.clock
		if s.Probe != r.probe {
			// At most one late echo per form. Never roll back an already observed
			// current probe, or extend the grace period after a stalled scan.
			if r.previousProbe == "" || s.Probe != r.previousProbe ||
				now.Sub(r.sent) >= probeGrace || now.Sub(r.previousClock.sent) >= probeInterval+time.Second+probeGrace ||
				!previous.seen.Before(r.sent) {
				continue
			}
			q = r.previousClock
		}
		if ready {
			final := filepath.Join(folder, id+".json")
			if !known {
				// Directory enumeration can return the ready file first.
				if old, valid := readFormSignal(final); valid && old.Instance == id &&
					old.Session == session && old.Channel == channel && old.Seq >= s.Seq {
					continue
				}
			}
			// Same directory, no delete-before-rename. Keep the old signal on error.
			if os.Rename(path, final) != nil {
				continue
			}
		}
		prior := previous.measurement
		if !previous.fresh(now) || (!q.scheduled && r.lastMeasurement.After(prior.received) && q.sent.After(r.lastMeasurement)) {
			// A scheduled window passed without a response, or contact was lost.
			prior = clockSample{}
		}
		if s.DetailsRef != "" {
			s.monitor.attempt = s.DetailsRef
			if previous.monitor.attempt == s.DetailsRef && previous.Build != "" {
				s.Build, s.Capabilities = previous.Build, previous.Capabilities
				s.monitor = previous.monitor
				s.Connection, _ = s.monitor.diagnostics(s.Enabled, s.ApprovalMode)
			}
		}
		// Compact signals advertise clock support through the cached form details.
		sample := q.accept(s, prior, time.Now())
		s.Clock = nil
		if previous.fresh(now) && previous.monitor.attempt == s.monitor.attempt {
			s.monitor.started = previous.monitor.started
		} else if s.Seq == 1 || s.firstReport || (known && s.monitor.attempt != "" && previous.monitor.attempt != s.monitor.attempt) {
			s.monitor.started = now
		}
		r.forms[id] = formObservation{formSignal: s, seen: now, measurement: sample}
	}
}

func readFormSignal(path string) (formSignal, bool) {
	var s formSignal
	if plain(path, false) != nil {
		return s, false
	}
	data, err := readBytes(path, 4096)
	if err != nil || json.Unmarshal(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), &s) != nil {
		return s, false
	}
	if s.Version != 1 || len(s.Capabilities) > 32 {
		return s, false
	}
	if s.DetailsRef != "" {
		if !canonical(s.DetailsRef) || s.Build != "" || s.Connection != nil || len(s.Capabilities) != 0 {
			return s, false
		}
	} else if !epfVersion.MatchString(s.Build) {
		return s, false
	}
	raw := s.Connection
	s.Connection, _ = validatedConnection(raw)
	s.monitor.update(s.Connection, raw)
	if attempt, ok := raw["form_attempt"].(string); ok && canonical(attempt) {
		s.monitor.attempt = attempt
		s.firstReport = raw["continued"] == false
	}
	switch s.State {
	case "idle", "waiting_executor", "paused", "busy", "awaiting_approval":
		return s, true
	}
	return s, false
}
