package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// These are snapshots, not executable requests. A finish is self-contained
// even when the start has been evicted. No arguments, payloads or error text.
type debugNotice struct {
	Seq      int64  `json:"seq"`
	StartSeq int64  `json:"start_seq"`
	ID       string `json:"id"`
	Tool     string `json:"tool"`
	Phase    string `json:"phase"`
	Start    int64  `json:"started_ms"`
	MS       int64  `json:"execution_ms"`
	Outcome  string `json:"outcome"`
	Reason   string `json:"reason"`
	Monitor  bool   `json:"monitor"`
}

type debugBatch struct {
	Stream  string        `json:"stream"`
	Dropped int64         `json:"dropped"`
	Events  []debugNotice `json:"events"`
}

// One stream per committed form lease. Only the reader advances the watermark.
// Never hold this lock over I/O, including a write to the history database.
type debugQueue struct {
	mu                     sync.Mutex
	stream                 string
	next, offered, dropped int64
	pending                []debugNotice
}

const debugQueueLimit = 600

func (q *debugQueue) push(n debugNotice) int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stream == "" {
		q.stream = uuid.NewString()
	}
	q.next++
	n.Seq = q.next
	if n.Phase == "start" {
		n.StartSeq = n.Seq
	}
	if len(q.pending) >= debugQueueLimit {
		q.pending = q.pending[1:]
		q.dropped++
	}
	q.pending = append(q.pending, n)
	return n.Seq
}

func (q *debugQueue) batch(stream string, ack int64, limit int) debugBatch {
	q.mu.Lock()
	defer q.mu.Unlock()
	if stream == q.stream && ack > 0 && ack <= q.offered {
		for len(q.pending) > 0 && q.pending[0].Seq <= ack {
			q.pending = q.pending[1:]
		}
	}
	events := slices.Clone(q.pending[:min(len(q.pending), limit)])
	if len(events) > 0 {
		q.offered = events[len(events)-1].Seq
	}
	return debugBatch{Stream: q.stream, Dropped: q.dropped, Events: events}
}

var journalTools = sync.OnceValue(func() map[string]bool {
	names := make(map[string]bool)
	for _, t := range debugTools(true, true) {
		names[t.Name] = true
	}
	return names
})

// The dbgs handlers return typed successes and SDK errors. Classify only
// known errors. In particular an absent reply is never a positive receipt.
func debugOutcome(result mcp.Result, err error) (string, string) {
	r, _ := result.(*mcp.CallToolResult)
	var code string
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "error", "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled", "cancelled"
	case err != nil:
		code = err.Error()
	case r == nil:
		return "unknown", "delivery_unknown"
	case r.IsError:
		if len(r.Content) > 0 {
			if p, ok := r.Content[0].(*mcp.TextContent); ok && p != nil {
				code = p.Text
			}
		}
	case r.StructuredContent == nil:
		return "unknown", "delivery_unknown"
	default:
		if out, ok := r.StructuredContent.(object); ok && (out["success"] == false || out["lifecycle_outcome"] == "unknown") {
			return classify(out)
		}
		return "success", ""
	}
	switch code {
	case "attach from this MCP session first", "attach from this embedded MCP session first", "debug_attach from this MCP session first", "another MCP session owns the debugger", "access_denied", "permission denied", "mode_deny", "user_declined":
		return "denied", "access_denied"
	case "cancelled", "canceled", "context canceled":
		return "cancelled", "cancelled"
	case "timeout", "context deadline exceeded":
		return "error", "timeout"
	case "delivery_unknown", "connection_lost", "consumer_changed":
		return "unknown", "delivery_unknown"
	}
	if strings.Contains(code, "context deadline exceeded") {
		return "error", "timeout"
	}
	if strings.Contains(code, "context canceled") {
		return "cancelled", "cancelled"
	}
	if strings.Contains(code, "not confirmed;") {
		return "unknown", "delivery_unknown"
	}
	return "error", "tool_error"
}

type debugSink struct {
	monitor  *proxyMonitor
	channel  string
	route    *dvcRoute
	queue    *debugQueue
	delivery string
}

type debugCall struct {
	start  time.Time
	notice debugNotice
	trace  *callTrace
	queue  *debugQueue
}

func (s debugSink) begin(id, name, transport, task string, at time.Time) *debugCall {
	if !journalTools()[name] {
		return nil
	}
	c := &debugCall{start: at, queue: s.queue, notice: debugNotice{ID: id, Tool: name, Phase: "start", Start: at.UnixMilli(), Outcome: "active"}}
	if m := s.monitor; m != nil && m.history != nil && m.history.db != nil {
		info, ok := m.observationSource(s.channel)
		if !ok && !m.explicitScope && debugHistorySource(s.channel) {
			info, ok = m.history.historySource(s.channel)
		}
		if ok && info.dvc == s.route {
			c.trace = &callTrace{id: id, channel: s.channel, h: m.history, sourceKey: info.storageKey(s.channel)}
			e := callEvent{Stage: "started", Tool: name, Transport: transport, At: at, sourceConnection: info.Connection, FormJournal: s.delivery}
			if m.usePassword && m.password != nil {
				e.taskHash = taskDigest(task)
			}
			c.notice.Monitor = c.trace.event(e)
		}
	}
	if c.queue != nil {
		c.notice.StartSeq = c.queue.push(c.notice)
	}
	return c
}

func (c *debugCall) finish(at time.Time, outcome, reason string) bool {
	if c == nil {
		return false
	}
	n := c.notice
	n.Phase, n.Outcome, n.Reason = "finish", outcome, reason
	n.MS = max(int64(0), at.Sub(c.start).Milliseconds())
	n.Monitor = c.trace.event(callEvent{Stage: "returned", At: at, Duration: &n.MS, Outcome: outcome, Reason: reason}) && n.Monitor
	if c.queue != nil {
		c.queue.push(n)
	}
	return n.Monitor
}

func (s debugSink) observe(ctx context.Context, req *mcp.CallToolRequest, next mcp.MethodHandler) (result mcp.Result, err error) {
	transport := "Streamable HTTP"
	if req.Session.ID() == "" {
		transport = "SSE"
	}
	task, _ := req.Params.Meta[taskMetaKey].(string)
	call := s.begin(uuid.NewString(), req.Params.Name, transport, task, time.Now())
	defer func() {
		outcome, reason := debugOutcome(result, err)
		call.finish(time.Now(), outcome, reason)
	}()
	return next(ctx, "tools/call", req)
}
