package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const debugJournalHeader = "X-Toolkit-Debug-Journal"
const debugJournalCap = "debug_journal_v1"

func (s *dvcSession) ackJournal(raw []byte) bool {
	var ack struct {
		Generation string `json:"generation"`
		Stream     string `json:"journal_stream"`
		Seq        int64  `json:"journal_ack"`
	}
	if len(raw) > 256 || dvcDecode(raw, &ack) != nil || ack.Generation != s.gen || !dvcUUID(ack.Stream) || ack.Seq <= 0 {
		return false
	}
	s.journal.batch(ack.Stream, ack.Seq, 0)
	return true
}

// The registration receipt is issued by the proxy. MCP headers and arguments
// are never used to address a form. A new attempt gets a fresh queue.
func (r *channelRegistry) registerJournal(name, instance, receipt string, file bool) *debugQueue {
	if receipt == "" {
		return nil
	}
	r.router.Lock()
	defer r.router.Unlock()
	l := r.lanes[name]
	if l == nil || l.fileChannel != file {
		return nil
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	f := l.registration.forms[instance]
	if f.receipt != receipt || f.lease == nil || !f.lease.current() || l.parked || l.retired {
		return nil
	}
	if f.journal == nil {
		f.journal = new(debugQueue)
		l.registration.forms[instance] = f
	}
	return f.journal
}

func (r *channelRegistry) pollDebugJournal(w http.ResponseWriter, b channelBinding, instance, receipt, value string) {
	if value == "" {
		return
	}
	w.Header().Set(debugJournalHeader, "1")
	parts := strings.Split(value, "/")
	if len(parts) != 4 || parts[0] != "1" || parts[1] != receipt {
		return
	}
	q := r.registerJournal(b.name, instance, receipt, false)
	if q == nil {
		return
	}
	ack, _ := strconv.ParseInt(parts[3], 10, 64)
	batch := q.batch(parts[2], ack, 12)
	if len(batch.Events) > 0 {
		data, _ := json.Marshal(batch)
		w.Header().Set(debugJournalHeader, base64.StdEncoding.EncodeToString(data))
	}
}

func (l *lane) debugSinkLocked() debugSink {
	s := debugSink{monitor: l.monitor, channel: l.name, delivery: "no_form"}
	if len(l.registration.forms) > 1 {
		s.delivery = "ambiguous"
		return s
	}
	for _, f := range l.registration.forms {
		if f.lease != nil && f.lease.current() && f.lease.stamp() == l.registration.route {
			s.queue = f.journal
			s.delivery = "unsupported"
		}
	}
	if l.fileChannel && l.registration.route.owner == nil {
		if f := l.fileJournal; f != nil && l.directory == f.dir {
			s.queue = f.queue
		}
	}
	if s.queue != nil {
		s.delivery = "queued"
	}
	return s
}

// For fixed file channels without auto-registration use the proved presence
// challenge, session directory, instance and connection attempt together.
type fileJournalTarget struct {
	instance, attempt, dir string
	queue                  *debugQueue
}

func (l *lane) fileJournalLocked(dir string, now time.Time) (*fileJournalTarget, formSignal) {
	if l.directory != dir || l.retired || l.parked {
		return nil, formSignal{}
	}
	var current formSignal
	for id, f := range l.visibleFormsLocked() {
		if !f.fresh(now) {
			continue
		}
		if current.Instance != "" {
			l.fileJournal = nil
			return nil, formSignal{}
		}
		current = f.formSignal
		current.Instance = id
	}
	if current.Instance == "" {
		return nil, formSignal{}
	}
	if !canonical(current.JournalAttempt) || !canonical(current.Instance) {
		l.fileJournal = nil
		return nil, formSignal{}
	}
	t := l.fileJournal
	if t == nil || t.dir != dir || t.attempt != current.JournalAttempt || t.instance != current.Instance {
		t = &fileJournalTarget{current.Instance, current.JournalAttempt, dir, new(debugQueue)}
	}
	if l.registration.route.owner != nil {
		f := l.registration.forms[current.Instance]
		if f.attempt != t.attempt || f.journal == nil || f.receipt != current.JournalLease || len(l.registration.forms) != 1 {
			return nil, formSignal{}
		}
		t.queue = f.journal
	}
	l.fileJournal = t
	return t, current
}

func (f *fileJournalTarget) deliver(s formSignal) {
	if f == nil {
		return
	}
	folder := filepath.Join(filepath.Dir(f.dir), "presence")
	if plain(folder, true) != nil {
		return
	}
	path := filepath.Join(folder, f.attempt+".debug.json")
	batch := f.queue.batch(s.JournalStream, s.JournalAck, 64)
	if len(batch.Events) == 0 {
		if batch.Stream != "" && s.JournalStream == batch.Stream && plain(path, false) == nil {
			_ = os.Remove(path)
		}
		return
	}
	// Atomic replacement; retry unacknowledged notices, never a tool call.
	_ = publish(path, object{"session": s.Session, "attempt": f.attempt, "instance": f.instance, "journal": batch})
}

func (r *dvcRoute) debugSink(gen string) debugSink {
	r.mu.Lock()
	defer r.mu.Unlock()
	sink := debugSink{monitor: r.h.monitor, channel: r.name, route: r, delivery: "unsupported"}
	if s := r.active; s == nil || s.gen != gen || r.resetting {
		sink.delivery = "stale"
	} else if s.journal != nil {
		sink.queue = s.journal
		sink.delivery = "queued"
	}
	return sink
}
