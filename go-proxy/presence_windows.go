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
	maxForms      = 128
)

type formSignal struct {
	Version      int
	Channel      string
	Session      string
	Instance     string
	State        string
	Build        string
	Probe        string
	Seq          uint64
	Capabilities []string
}

type formObservation struct {
	formSignal
	seen time.Time // local monotonic clock, never a timestamp from the redirected drive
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

// One reader per configured file channel. Only immutable snapshots leave this worker.
type presenceReader struct {
	presenceSnapshot
	probe  string
	sent   time.Time
	cursor int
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
		l.mutex.Unlock()
		if dir == "" {
			continue
		}
		reader.scan(dir, l.name, time.Now())
		snapshot := presenceSnapshot{reader.session, maps.Clone(reader.forms)}
		l.mutex.Lock()
		if l.directory == dir {
			l.presence = snapshot
		}
		l.mutex.Unlock()
	}
}

// A restarted proxy can resume a journal with the very same session UUID.
// Require an echo of our own challenge even then. Never update admission or lastSeen.
func (r *presenceReader) scan(sessionDir, channel string, now time.Time) {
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
	// On the rotation tick a form may just have published its last signal
	// before a synchronous call. Accept that echo for this scan only.
	previousProbe := ""
	if r.probe == "" || now.Sub(r.sent) >= probeInterval {
		if now.Sub(r.sent) < probeInterval+time.Second {
			previousProbe = r.probe
		}
		r.probe = uuid.NewString()
		r.sent = now
		if err = publish(filepath.Join(folder, "probe.json"), object{"version": 1, "id": r.probe, "session": session, "channel": channel}); err != nil {
			r.probe = ""
			return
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
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !canonical(id) {
			continue
		}
		s, ok := readFormSignal(filepath.Join(folder, name))
		if !ok || s.Instance != id || s.Channel != channel || s.Session != session {
			continue
		}
		if s.Probe != r.probe && (previousProbe == "" || s.Probe != previousProbe) {
			continue
		}
		previous, known := r.forms[id]
		if s.Seq <= previous.Seq || (!known && len(r.forms) >= maxForms) {
			continue
		}
		r.forms[id] = formObservation{s, now}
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
	if s.Version != 1 || !epfVersion.MatchString(s.Build) || len(s.Capabilities) > 32 {
		return s, false
	}
	switch s.State {
	case "idle", "waiting_executor", "paused", "busy", "awaiting_approval":
		return s, true
	}
	return s, false
}
