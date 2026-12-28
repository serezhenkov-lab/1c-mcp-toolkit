package main

import (
	"context"
	"encoding/json"

	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpreport"
	"toolkit-proxy/internal/rdpterminal"
)

func (t *agentTerminal) reportCatalog(ctx context.Context, s *agentSession) ([]rdpreport.Descriptor, error) {
	if t.current(s.link.ID(), "list_tasks") != s {
		return nil, rdplink.ErrDenied
	}
	b, e := s.link.Call(ctx, "list_tasks", nil, false)
	if e == nil && t.current(s.link.ID(), "list_tasks") == s {
		switch string(b) {
		case `"unsupported_action"`:
			return nil, rdpreport.ErrAction
		case `"version_conflict"`:
			return nil, rdpreport.ErrVersionConflict
		}
	}
	var list []rdpreport.Descriptor
	if e != nil || rdplink.Decode(b, &list) != nil || list == nil || len(list) > 8 || t.current(s.link.ID(), "list_tasks") != s {
		return nil, rdpreport.ErrCatalog
	}
	seen := map[string]bool{}
	for _, d := range list {
		if seen[d.ID] {
			return nil, rdpreport.ErrCatalog
		}
		seen[d.ID] = true
		if e := d.Validate(); e != nil {
			return nil, e
		}
	}
	return list, nil
}

// Store only hashes. Up to 3 optional fields give at most 8 equivalent
// encodings. An exact retry needs no live definition, even after rollback.
func reportProof(a agentArgs) string {
	fields := map[string]any{}
	for k, v := range a.Parameters {
		var x any
		if json.Unmarshal(v, &x) != nil {
			return ""
		}
		switch x.(type) {
		case float64:
			var n int
			if json.Unmarshal(v, &n) != nil || n < 1 || n > 100 {
				return ""
			}
		case string, bool:
		default:
			return ""
		}
		fields[k] = x
	}
	b, _ := json.Marshal(fields)
	return rdpops.Hash(a.Task, a.Version, string(b))
}
func reportProofs(d rdpreport.Descriptor, q rdpreport.Request) []string {
	var out []string
	for mask := 0; mask < 1<<len(d.Fields); mask++ {
		a := agentArgs{Task: q.Task, Version: q.Version, Parameters: map[string]json.RawMessage{}}
		for i, f := range d.Fields {
			if mask&(1<<i) != 0 {
				continue
			}
			var v any
			switch f.Role {
			case "limit":
				v = q.Values.Limit
			case "level":
				v = q.Values.Level
			case "summary":
				v = q.Values.Summary
			}
			a.Parameters[f.Name], _ = json.Marshal(v)
		}
		if bound, e := d.Bind(a.Parameters); e == nil && bound == q {
			out = append(out, reportProof(a))
		}
	}
	return out
}
func (t *agentTerminal) saveScenario(op rdpops.Operation, r rdpterminal.Report) bool {
	owner := t.peer.PairID()
	old, _, e := t.hub.ledger.Report(owner, op.ID)
	v := r.Scenario
	if e != nil || v == nil || v.Version != old.Version || !v.Valid() || r.Process != nil || r.Task != nil || (r.Operation.State == rdpops.Succeeded) != (v.Steps == 3) {
		return false
	}
	return t.hub.ledger.SaveReport(owner, op.ID, nil, *v) == nil
}

// Don't disclose a cached receipt using only the last heartbeat. A local
// policy change, pause or trust revocation may have preceded this request.
func (t *agentTerminal) accessNow(ctx context.Context, s *agentSession, method string) bool {
	if s == nil {
		return false
	}
	_, e := s.link.Call(ctx, "status", nil, false)
	return e == nil && t.current(s.link.ID(), method) == s
}
func (t *agentTerminal) runReport(ctx context.Context, s *agentSession, a agentArgs) object {
	owner := t.peer.PairID()
	l := t.hub.ledger
	prior, e := l.Get(owner, a.ID)
	if e == nil {
		if prior.Kind != "run_report" || !l.MatchReport(owner, a.ID, reportProof(a)) {
			return failure("request_conflict")
		}
		if !t.accessNow(ctx, s, "run_report") {
			return failure("not_allowed")
		}
		return t.refresh(ctx, s, prior)
	}
	if e != rdpops.ErrNotFound {
		return failure(e.Error())
	}
	list, e := t.reportCatalog(ctx, s)
	if e != nil {
		return failure(e.Error())
	}
	var d rdpreport.Descriptor
	for _, row := range list {
		if row.ID == a.Task {
			d = row
			break
		}
	}
	if d.ID == "" {
		return failure("unknown_task")
	}
	if d.Version != a.Version {
		return failure("unknown_task_version")
	}
	q, e := d.Bind(a.Parameters)
	if e != nil {
		return failure(e.Error())
	}
	current := func() bool {
		return ctx.Err() == nil && t.current(a.Session, "run_report") == s && t.current(a.Session, "run_task") == s && t.current(a.Session, "list_tasks") == s
	}
	if !current() {
		return failure("stale_or_unavailable_session")
	}
	op, fresh, e := l.Reserve(owner, a.ID, "run_report", rdpops.Hash(owner, "report", q.Task), q.Fingerprint())
	if e != nil {
		return failure(e.Error())
	}
	if !fresh {
		return t.output(op)
	}
	j := agentJob{session: a.Session}
	if l.SaveReport(owner, a.ID, reportProofs(d, q), rdpreport.Result{Version: d.Version}) != nil {
		return t.finishAction(op, j, rdpops.Rejected, "journal_unavailable")
	}
	b, _ := json.Marshal(rdpreport.Invocation{ID: a.ID, Request: q})
	raw, e := s.link.CallChecked(ctx, "run_report", b, false, current)
	if e == rdplink.ErrSkipped || e == rdplink.ErrFull {
		return t.finishAction(op, j, rdpops.Rejected, "not_issued")
	}
	var r rdpterminal.Report
	if e != nil || t.current(a.Session, "run_report") != s || rdplink.Decode(raw, &r) != nil || !matchesReport(r, op) || !t.saveScenario(op, r) {
		return t.finishAction(op, j, rdpops.Unknown, "check_terminal")
	}
	return t.finishAction(op, j, r.Operation.State, "")
}
