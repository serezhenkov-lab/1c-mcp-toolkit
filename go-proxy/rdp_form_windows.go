package main

import (
	"context"
	"encoding/json"

	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpterminal"
)

func (a agentArgs) formRequest() rdpterminal.FormRequest {
	return rdpterminal.FormRequest{ID: a.ID, Launch: a.LaunchID, Target: a.Target, Expected: a.Expected}
}

func (t *agentTerminal) formAction(ctx context.Context, s *agentSession, m string, a agentArgs) object {
	q := a.formRequest()
	if !q.Valid(m) {
		return failure("user_required")
	}
	if t.hub.cfg.AgentTerminals[t.name].Access.Negotiated(s.link) != "development" || !t.accessNow(ctx, s, m) {
		return failure("not_allowed")
	}
	owner := t.peer.PairID()
	op, fresh, e := q.Reserve(t.hub.ledger, owner, m)
	if e != nil {
		return failure(e.Error())
	}
	if !fresh {
		return t.refresh(ctx, s, op)
	}
	if m == "type_test_digits" {
		t.mu.Lock()
		launch := t.jobs[q.Launch]
		t.mu.Unlock()
		if launch.session != a.Session || t.readiness(launch) != "ready" {
			return t.finishAction(op, agentJob{session: a.Session}, rdpops.Rejected, "launch_unavailable")
		}
	}
	b, _ := json.Marshal(q)
	data, err := s.link.CallChecked(ctx, m, b, false, func() bool { return t.current(a.Session, m) == s })
	job := agentJob{session: a.Session}
	if err == rdplink.ErrSkipped || err == rdplink.ErrFull {
		return t.finishAction(op, job, rdpops.Rejected, "not_issued")
	}
	var result rdpterminal.FormResult
	if err == nil && rdplink.Decode(data, &result) == nil && result.Operation.ID == op.ID && result.Operation.Kind == m && t.current(a.Session, m) == s {
		switch result.Operation.State {
		case rdpops.Succeeded:
			if result.Reason == "" {
				return t.finishAction(op, job, rdpops.Succeeded, "")
			}
		case rdpops.Rejected:
			switch result.Reason {
			case "user_required", "desktop_unavailable", "foreground_unavailable", "form_inactive", "form_unavailable", "form_busy", "context_changed", "launch_unavailable":
				return t.finishAction(op, job, rdpops.Rejected, result.Reason)
			}
		}
	}
	return t.finishAction(op, job, rdpops.Unknown, "check_terminal")
}
