package main

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpreport"
)

const terminalCallLimit = 256
const terminalPageSize = 50

// Startup fixes the viewer allowlist. No database channel is created for a
// terminal. A bounded, per-terminal history keeps its calls out of 1C totals.
type monitorAgents struct {
	names   []string
	sources map[string]func() object
	mu      sync.Mutex
	history map[string][]terminalCall
}

type terminalCall struct {
	At       int64  `json:"at_ms"`
	Terminal string `json:"terminal"`
	Tool     string `json:"tool"`
	ID       string `json:"request_id,omitempty"`
	State    string `json:"state"`
	Duration int64  `json:"duration_ms"`
}

func validMonitorTerminals(names []string) bool {
	if len(names) > 32 {
		return false
	}
	seen := map[string]bool{}
	for _, name := range names {
		key := strings.ToLower(name)
		if !rdplink.ValidName.MatchString(name) || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func (m *proxyMonitor) connectAgents(h *agentHub) {
	if m == nil || h == nil {
		return
	}
	m.agentHub = h
	if len(m.agents.names) == 0 {
		return
	}
	a := &m.agents
	a.sources = map[string]func() object{}
	a.history = map[string][]terminalCall{}
	for _, name := range a.names {
		// Resolve on each read from the same immutable map as the MCP and TLS routes.
		a.sources[name] = func() object {
			if !h.life.TryRLock() {
				return nil
			}
			defer h.life.RUnlock()
			t := h.routes()[name]
			if t == nil || !t.authorized() {
				return nil
			}
			row := t.monitorSnapshot()
			row["channels"] = m.pairChannels(t)
			if !t.authorized() {
				return nil
			}
			return row
		}
	}
	if len(a.sources) > 0 {
		h.observe = m.observeAgent
	}
}

func knownTerminalTool(name string) bool {
	for _, tool := range agentTools {
		if name != "" && tool.name == name {
			return true
		}
	}
	return false
}

func terminalState(raw string) string {
	switch raw {
	case "starting", "running", "waiting_user", "unknown", "succeeded", "failed", "rejected", "reviewed", "accepted", "interrupted", "reused", "paused", "conflict":
		return raw
	}
	return "unknown"
}

// This hook is called once at the outer MCP boundary, never for a chunk or a
// heartbeat. Accept only schema identifiers; never accept arguments or errors.
func (m *proxyMonitor) observeAgent(terminal, tool, id, state string, elapsed time.Duration) {
	if m == nil || m.agents.sources[terminal] == nil || !knownTerminalTool(tool) {
		return
	}
	if !rdpops.ValidID(id) {
		id = ""
	}
	event := terminalCall{time.Now().UTC().UnixMilli(), terminal, tool, id, terminalState(state), max(int64(0), elapsed.Milliseconds())}
	a := &m.agents
	a.mu.Lock()
	defer a.mu.Unlock()
	calls := a.history[terminal]
	if len(calls) == terminalCallLimit {
		copy(calls, calls[1:])
		calls = calls[:len(calls)-1]
	}
	a.history[terminal] = append(calls, event)
}

func safeTerminalTime(v any) int64 {
	ms, _ := v.(int64)
	if ms < 0 || ms > 253402300799999 {
		return 0
	}
	return ms
}

func (m *proxyMonitor) terminalSnapshots(filter string) []object {
	var out []object
	if len(m.agents.sources) == 0 {
		return nil
	}
	channels := m.visible()
	for _, name := range m.agents.names {
		source := m.agents.sources[name]
		if source == nil || filter != "" && filter != name {
			continue
		}
		raw := source()
		if raw == nil || raw["terminal"] != name {
			continue
		}
		protocol, _ := raw["protocol"].(int)
		sessions, jobs := []object{}, []object{}
		rows, _ := raw["sessions"].([]object)
		for _, s := range rows {
			state, _ := s["state"].(string)
			if state != "online" && state != "paused" {
				state = "offline"
			}
			tools := []string{}
			if state == "online" {
				names, _ := s["tools"].([]string)
				for _, tool := range names {
					if knownTerminalTool(tool) {
						tools = append(tools, tool)
					}
				}
			}
			mode, _ := s["access_mode"].(string)
			switch mode {
			case "observe", "standard", "development", "legacy":
			default:
				mode = "legacy"
			}
			sessions = append(sessions, object{"access_mode": mode, "state": state, "last_seen_ms": safeTerminalTime(s["last_seen_ms"]), "tools": tools})
		}
		rows, _ = raw["jobs"].([]object)
		for _, j := range rows {
			id, _ := j["request_id"].(string)
			method, _ := j["method"].(string)
			tool := agentTools[method].name
			if !rdpops.ValidID(id) || tool == "" {
				continue
			}
			state, _ := j["state"].(string)
			job := object{"request_id": id, "tool": tool, "state": terminalState(state), "updated_ms": safeTerminalTime(j["updated_ms"])}
			if v, ok := j["scenario"].(rdpreport.Result); method == "run_task" && ok && v.Valid() {
				// Only allowlisted metadata, no input, row counts, filenames or digests.
				job["version"], job["steps"], job["runs"] = v.Version, v.Steps, v.Runs
				if v.Reason != "" {
					job["reason"] = v.Reason
				}
				if v.Steps == 3 && state == "succeeded" {
					job["complete"] = v.Complete
				}
			}
			if method == "upload" || method == "download" {
				size, hasSize := j["size"].(int64)
				offset, hasOffset := j["offset"].(int64)
				if hasSize && hasOffset && size >= 0 && offset >= 0 && offset <= size {
					job["size"], job["offset"] = size, offset
				}
			}
			channel, _ := j["channel"].(string)
			if c, ok := channels[channel]; ok && !c.obsolete && validChannel.MatchString(channel) && (method == "ensure_toolkit" || method == "start_1c") {
				job["channel"] = channel
				switch ready, _ := j["toolkit"].(string); ready {
				case "unverified", "absent", "connected", "conflict", "no_delegation", "wrong_connection", "read_failed", "ready":
					job["toolkit"] = ready
				}
			}
			jobs = append(jobs, job)
		}
		links, _ := raw["channels"].([]string)
		visibleLinks := []string{}
		for _, ch := range links {
			if c, ok := channels[ch]; ok && !c.obsolete && validChannel.MatchString(ch) {
				visibleLinks = append(visibleLinks, ch)
			}
		}
		out = append(out, object{"terminal": name, "protocol": protocol, "sessions": sessions, "jobs": jobs, "channels": visibleLinks})
	}
	return out
}

func (m *proxyMonitor) terminalHistory(w http.ResponseWriter, q url.Values) {
	for key, values := range q {
		switch key {
		case "terminal", "request_id", "tool", "state", "q", "page":
		default:
			w.WriteHeader(400)
			return
		}
		if len(values) != 1 || len(values[0]) > 128 {
			w.WriteHeader(400)
			return
		}
	}
	page := 0
	if q.Has("page") {
		n, err := strconv.Atoi(q.Get("page"))
		if err != nil || n < 0 || n > 32*terminalCallLimit/terminalPageSize {
			w.WriteHeader(400)
			return
		}
		page = n
	}
	name, id, tool, state, search := q.Get("terminal"), q.Get("request_id"), q.Get("tool"), q.Get("state"), strings.ToLower(q.Get("q"))
	if id != "" && (name == "" || !rdpops.ValidID(id)) {
		w.WriteHeader(404)
		return
	}
	snapshots := m.terminalSnapshots(name)
	if len(snapshots) == 0 {
		w.WriteHeader(404)
		return
	}

	// Resolve visibility first. Unknown and inaccessible terminals share one
	// response. Filters, groups, job details and counts see only this scope.
	var events []terminalCall
	var detail object
	reports := map[[2]string]int{}
	for _, snapshot := range snapshots {
		key := snapshot["terminal"].(string)
		for _, j := range snapshot["jobs"].([]object) {
			if n, ok := j["runs"].(int); ok {
				reports[[2]string{key, j["request_id"].(string)}] = n
			}
		}
		if id != "" {
			for _, job := range snapshot["jobs"].([]object) {
				if job["request_id"] == id {
					detail = job
					break
				}
			}
		}
		m.agents.mu.Lock()
		events = append(events, m.agents.history[key]...)
		m.agents.mu.Unlock()
	}
	calls := events[:0]
	groups := map[string]int{}
	tasks := map[[2]string]bool{}
	polls, failures := 0, 0
	found := detail != nil || id == ""
	for _, e := range events {
		if id != "" && e.ID != id {
			continue
		}
		found = true
		if tool != "" && tool != e.Tool || state != "" && state != e.State ||
			search != "" && !strings.Contains(strings.ToLower(e.Terminal+" "+e.ID+" "+e.Tool+" "+e.State), search) {
			continue
		}
		calls = append(calls, e)
		groups[e.Tool]++
		if e.Tool == "rdp_task_status" || e.Tool == "rdp_status" {
			polls++
		} else if e.ID != "" && e.State != "rejected" && e.State != "conflict" {
			tasks[[2]string{e.Terminal, e.ID}] = true
		}
		if e.State == "failed" || e.State == "rejected" || e.State == "conflict" {
			failures++
		}
	}
	if !found {
		w.WriteHeader(404)
		return
	}
	slices.Reverse(calls)
	slices.SortStableFunc(calls, func(a, b terminalCall) int { return int(b.At - a.At) })
	start := min(len(calls), page*terminalPageSize)
	result := object{"count": len(calls), "polls": polls, "tasks": len(tasks), "failures": failures, "groups": groups,
		"calls": append([]terminalCall{}, calls[start:min(start+terminalPageSize, len(calls))]...),
		"limit": terminalCallLimit, "size": terminalPageSize}
	runs, known := 0, 0
	for k := range tasks {
		if n, ok := reports[k]; ok {
			runs += n
			known++
		}
	}
	if known > 0 {
		result["report_runs"] = runs
		result["report_receipts"] = known
	}
	if detail != nil {
		result["job"] = detail
	}
	writeJSON(w, 200, result)
}
