package main

import (
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Only the loopback adapter negotiates a private capability. Never accept
// a caller-provided UUID from the JSON-RPC body as a journal identity.
type embeddedJournal struct {
	mu     sync.Mutex
	grants map[string]string
}

const debugStartHeader = "X-Toolkit-Debug-Start"

func (d *localDebugger) journalBinding(r *http.Request) string {
	if d.monitor == nil || d.monitor.explicitScope || d.monitor.history == nil || !d.monitor.history.localDebug.Load() || r.Header.Get("Origin") != "" {
		return ""
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	binding := r.Header.Get("X-Toolkit-Debug-Binding")
	n, errNum := strconv.Atoi(r.Header.Get("X-Toolkit-Debug-Session"))
	if err != nil || host != "127.0.0.1" || !dvcUUID(binding) || errNum != nil || n <= 0 {
		return ""
	}
	return binding + "/" + strconv.Itoa(n)
}

func (d *localDebugger) journalGrant(w http.ResponseWriter, r *http.Request) bool {
	key := d.journalBinding(r)
	if key == "" {
		return false
	}
	j := &d.embeddedJournal
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.grants == nil {
		j.grants = map[string]string{}
	}
	if r.Method == http.MethodGet && r.Header.Get(debugJournalHeader) == "1" {
		if len(j.grants) >= 128 || j.grants[key] != "" {
			return false
		}
		j.grants[key] = uuid.NewString()
		w.Header().Set(debugJournalHeader, j.grants[key])
		return true
	}
	if j.grants[key] == "" || j.grants[key] != r.Header.Get(debugJournalHeader) {
		return false
	}
	if r.Method == http.MethodDelete && r.Header.Get("Mcp-Session-Id") == "" {
		delete(j.grants, key)
	}
	return true
}

type nativeNotice struct {
	ID        string `json:"id"`
	Tool      string `json:"tool"`
	Start     int64  `json:"started_ms"`
	Transport string `json:"transport"`
	MS        int64  `json:"execution_ms"`
	Outcome   string `json:"outcome"`
}

func (d *localDebugger) nativeStart(n nativeNotice) *debugCall {
	at := time.UnixMilli(n.Start)
	if !dvcUUID(n.ID) || !journalTools()[n.Tool] || strings.HasPrefix(n.Tool, "debug_measure_") && d.profiles == nil ||
		(n.Transport != "Streamable HTTP" && n.Transport != "SSE") || at.Before(time.Now().Add(-24*time.Hour)) || at.After(time.Now().Add(time.Minute)) {
		return nil
	}
	return (debugSink{monitor: d.monitor, channel: embeddedDebugName, delivery: "native"}).begin(n.ID, n.Tool, n.Transport, "", at)
}

// Acknowledgement of a finish also carries the original start for the case
// where the adapter could not reach this endpoint on the first attempt.
// History deduplicates by ID and stage, including across a lost HTTP reply.
func (d *localDebugger) nativeFinish(w http.ResponseWriter, r *http.Request) {
	var n nativeNotice
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if dec.Decode(&n) != nil || n.MS < 0 || n.MS > 86400000 {
		w.WriteHeader(400)
		return
	}
	reason := ""
	switch n.Outcome {
	case "success":
	case "unknown":
		reason = "delivery_unknown"
	case "cancelled":
		reason = "cancelled"
	case "timeout":
		n.Outcome, reason = "error", "timeout"
	case "denied":
		reason = "access_denied"
	case "error":
		reason = "tool_error"
	default:
		w.WriteHeader(400)
		return
	}
	c := d.nativeStart(n)
	if c == nil {
		w.WriteHeader(400)
		return
	}
	if !c.notice.Monitor || !c.finish(c.start.Add(time.Duration(n.MS)*time.Millisecond), n.Outcome, reason) {
		w.WriteHeader(503)
		return
	}
	w.WriteHeader(204)
}
