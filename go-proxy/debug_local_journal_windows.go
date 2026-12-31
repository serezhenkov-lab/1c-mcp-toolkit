package main

import (
	"context"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// History-only names cannot collide with a routable channel. Never expose
// these sources on an explicitly scoped monitor or fabricate a dispatch lane.
const localDebugName = "@debug"
const embeddedDebugName = "@embedded"
const localJournalHeader = "X-Toolkit-Local-Journal"

func debugHistorySource(name string) bool {
	return name == localDebugName || name == embeddedDebugName
}

func callHistoryPath(path string) bool {
	return path == "/ui/log" || path == "/ui/stats" || path == "/ui/call"
}

func (h *callHistory) historySource(name string) (channelInfo, bool) {
	if h.localDebug.Load() && debugHistorySource(name) {
		return channelInfo{Connection: strings.TrimPrefix(name, "@")}, true
	}
	c, ok := h.allowed()[name]
	return c, ok
}
func (h *callHistory) historyScope() map[string]channelInfo {
	scope := h.allowed()
	if !h.localDebug.Load() {
		return scope
	}
	out := maps.Clone(scope)
	for _, name := range []string{localDebugName, embeddedDebugName} {
		out[name], _ = h.historySource(name)
	}
	return out
}

type localJournalConfig struct {
	DatabaseID string `json:"database_id"`
	InfobaseID string `json:"infobase_id"`
}

// Only the registered form confirms its session and the preconfigured local
// dbgs port. A caller of /debug/mcp cannot supply any of these fields.
func (r *channelRegistry) localDebugForm(name, instance, receipt, proof string) {
	cfg, ok := r.cfg.DebugLocalChannels[name]
	if !ok || r.cfg.debugPort == 0 || receipt == "" {
		return
	}
	raw, match := strings.CutPrefix(proof, strconv.Itoa(r.cfg.debugPort)+"/")
	number, err := strconv.ParseInt(raw, 10, 32)
	if !match || err != nil || number < 1 {
		return
	}
	r.router.Lock()
	defer r.router.Unlock()
	l := r.lanes[name]
	if l == nil {
		return
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	f := l.registration.forms[instance]
	if f.receipt == receipt && f.journal != nil && l.registration.database == cfg.DatabaseID && (f.debugNumber == 0 || f.debugNumber == int(number)) {
		f.debugNumber = int(number)
		l.registration.forms[instance] = f
	}
}

type localJournalBinding struct {
	sink  debugSink
	lane  *lane
	lease *formLease
}

func (d *localDebugger) matchLocalJournal(t dbgsTarget) *localJournalBinding {
	missing := &localJournalBinding{sink: debugSink{monitor: d.monitor, channel: localDebugName, delivery: "no_form"}}
	r := d.registry
	if r == nil || t.Number < 1 || !dvcUUID(strings.ToLower(t.SessionID)) || !dvcUUID(strings.ToLower(t.ID)) || !dvcUUID(strings.ToLower(t.BaseID)) {
		return missing
	}
	r.router.Lock()
	defer r.router.Unlock()
	var match *localJournalBinding
	for name, cfg := range r.cfg.DebugLocalChannels {
		if !strings.EqualFold(cfg.InfobaseID, t.BaseID) {
			continue
		}
		l := r.lanes[name]
		if l == nil {
			continue
		}
		l.mutex.Lock()
		if l.registration.database == cfg.DatabaseID && !l.retired && !l.parked && l.host == nil && !l.hostReleased {
			for _, f := range l.registration.forms {
				if f.debugNumber != t.Number || f.lease == nil || f.journal == nil || !f.lease.current() || f.lease.stamp() != l.registration.route || time.Since(f.seen) >= registrationTTL {
					continue
				}
				if match != nil || len(l.registration.forms) != 1 {
					l.mutex.Unlock()
					missing.sink.delivery = "ambiguous"
					return missing
				}
				match = &localJournalBinding{sink: l.debugSinkLocked(), lane: l, lease: f.lease}
			}
		}
		l.mutex.Unlock()
	}
	if match != nil {
		return match
	}
	return missing
}

type localCallKey struct{}
type pendingLocalCall struct {
	id, name string
	start    time.Time
	call     *debugCall
}

// Select the sink after the first confirmed attachment, then keep that exact
// lease through detach. A replacement registration must not inherit this UI.
func (d *localDebugger) beginLocalCall(ctx context.Context, b *localJournalBinding) {
	p, _ := ctx.Value(localCallKey{}).(*pendingLocalCall)
	if p == nil || p.call != nil || b == nil {
		return
	}
	sink := b.sink
	if l := b.lane; l != nil {
		l.mutex.Lock()
		f := l.registration.forms[b.lease.instance]
		if f.lease != b.lease || !b.lease.current() || l.parked || l.retired || len(l.registration.forms) != 1 || f.journal != sink.queue {
			sink.queue = nil
			sink.delivery = "stale"
		}
		l.mutex.Unlock()
	}
	p.call = sink.begin(p.id, p.name, "Streamable HTTP", "", p.start)
}

func (d *localDebugger) localJournalMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		c, ok := req.(*mcp.CallToolRequest)
		if !ok || method != "tools/call" || c.Params == nil || !journalTools()[c.Params.Name] || c.Params.Name == "debug_status" || strings.HasPrefix(c.Params.Name, "debug_measure_") {
			return next(ctx, method, req)
		}
		p := &pendingLocalCall{id: uuid.NewString(), name: c.Params.Name, start: time.Now()}
		ctx = context.WithValue(ctx, localCallKey{}, p)
		res, err := next(ctx, method, req)
		if p.call == nil {
			d.beginLocalCall(ctx, &localJournalBinding{sink: debugSink{monitor: d.monitor, channel: localDebugName, delivery: "unconfirmed"}})
		}
		out, reason := debugOutcome(res, err)
		p.call.finish(time.Now(), out, reason)
		return res, err
	}
}
