package main

import (
	"database/sql"
	"encoding/json"
	"slices"
	"time"
)

// Derived only on request. Reading a snapshot (even a successful one) is
// not evidence that a command reached 1C. Historical gaps stay visible.
const observationLimit = 500

type toolMetrics struct {
	Calls, MCPSuccess, Lookups, Reused, Dispatched, Receipts, Late, SummaryOnly int
	Succeeded, Failed, Rejected, Unknown, Pending, Unconfirmed                  int
	MCP, BeforeDispatch, RoundTrip, Execution                                   latency
}

type latency struct {
	Count    int
	P50, P95 *int64
	samples  []int64
}

func (l *latency) add(ms *int64) {
	if ms != nil && *ms >= 0 {
		l.samples = append(l.samples, *ms)
	}
}
func (l *latency) span(from, to time.Time) {
	if !from.IsZero() && !to.IsZero() && !to.Before(from) {
		ms := to.Sub(from).Milliseconds()
		l.add(&ms)
	}
}
func (l *latency) finish() {
	if n := len(l.samples); n > 0 {
		slices.Sort(l.samples)
		l.Count = n
		l.P50 = &l.samples[(50*n-1)/100]
		l.P95 = &l.samples[(95*n-1)/100]
	}
}

func (s *toolMetrics) observe(r *callRecord) {
	s.Calls++
	if r.MCP == "success" {
		s.MCPSuccess++
	}
	s.MCP.add(r.Duration)
	if r.Tool == "get_operation" || r.Tool == "get_operation_by_request_id" {
		s.Lookups++
		return
	}
	if !r.Times["reused"].IsZero() {
		s.Reused++
		return
	}
	sent := r.Times["dispatched"]
	if sent.IsZero() {
		return
	}
	s.Dispatched++
	s.BeforeDispatch.span(r.Start, sent)
	received := r.Times["received"]
	if !received.IsZero() {
		s.Receipts++
		s.RoundTrip.span(sent, received)
		s.Execution.add(r.Execution)
		for _, k := range []string{"returned", "stopped"} {
			if end := r.Times[k]; !end.IsZero() && received.After(end) {
				s.Late++
				break
			}
		}
	}
	if r.DeliveryStatus == "summary_only" {
		s.SummaryOnly++
	}
	// A snapshot can already confirm execution before the receipt event.
	// Never derive an execution outcome from an MCP or transport error.
	switch {
	case !r.Times["conflict"].IsZero(), r.OperationState == "unknown", r.Receipt == "unknown":
		s.Unknown++
	case r.ExecutionOutcome == "unknown" && r.DeliveryStatus == "pending" && (r.OperationState == "queued" || r.OperationState == "running" || r.OperationState == "awaiting_approval"):
		s.Pending++
	case r.ExecutionOutcome == "unknown":
		s.Unknown++
	case r.ExecutionOutcome == "succeeded":
		s.Succeeded++
	case r.ExecutionOutcome == "failed":
		s.Failed++
	case r.ExecutionOutcome == "rejected":
		s.Rejected++
	case r.DeliveryStatus == "not_dispatched":
		s.Unconfirmed++
	case !received.IsZero() && r.Receipt == "success":
		s.Succeeded++
	case !received.IsZero() && r.Receipt == "denied":
		s.Rejected++
	case !received.IsZero() && r.Receipt == "error" && r.Reason == "tool_error":
		s.Failed++
	case r.Outcome == "unknown" || r.Reason == "interrupted" || !r.Times["delivery_unknown"].IsZero():
		s.Unknown++
	case r.Outcome == "active" || r.OperationState == "queued" || r.OperationState == "running" || r.OperationState == "awaiting_approval":
		s.Pending++
	default:
		s.Unconfirmed++
	}
}

type toolSample struct {
	Count     int
	Truncated bool
	Tools     map[string]*toolMetrics
}

func recentTools(tx *sql.Tx, where string, args []any, total int) (toolSample, error) {
	sample := toolSample{Tools: map[string]*toolMetrics{}, Truncated: total > observationLimit}
	// Use the exact same transaction, filters and permitted channel keys as totals.
	rows, err := tx.Query("SELECT record FROM calls"+where+" ORDER BY started DESC,id DESC LIMIT ?", append(args, observationLimit)...)
	if err != nil {
		return sample, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var r callRecord
		if err = rows.Scan(&raw); err != nil {
			return sample, err
		}
		if err = json.Unmarshal(raw, &r); err != nil {
			return sample, err
		}
		s := sample.Tools[r.Tool]
		if s == nil {
			s = &toolMetrics{}
			sample.Tools[r.Tool] = s
		}
		s.observe(&r)
		sample.Count++
	}
	for _, s := range sample.Tools {
		for _, l := range []*latency{&s.MCP, &s.BeforeDispatch, &s.RoundTrip, &s.Execution} {
			l.finish()
		}
	}
	return sample, rows.Err()
}
