package main

import (
	"context"
	"time"

	"toolkit-proxy/internal/rdpterminal"
)

// Bound observation only. Never issue, cancel or infer a launch from a PID.
func (t *agentTerminal) waitForLaunch(ctx context.Context, a agentArgs) object {
	op, err := t.hub.ledger.Get(t.peer.PairID(), a.ID)
	if err != nil {
		return failure(err.Error())
	}
	switch op.Kind {
	case "start_1c", "ensure_toolkit", "run_task":
	default:
		return failure("invalid_params")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(a.WaitMS)*time.Millisecond)
	defer cancel()
	for {
		if t.current(a.Session, op.Kind) == nil {
			return failure("stale_or_unavailable_session")
		}
		var out object
		if ctx.Err() == nil {
			out = t.taskStatus(ctx, a.ID, a.Session)
		} else {
			// A cancelled wait must not initiate another probe.
			out = t.taskStatus(ctx, a.ID, "")
		}
		if out["success"] != true {
			return out
		}
		if reason := launchSignal(out); reason != "" && ctx.Err() == nil {
			if t.current(a.Session, op.Kind) == nil {
				return failure("stale_or_unavailable_session")
			}
			out["wait_result"] = reason
			return out
		}
		select {
		case <-ctx.Done():
			if t.current(a.Session, op.Kind) == nil {
				return failure("stale_or_unavailable_session")
			}
			out["wait_result"] = "timeout"
			if ctx.Err() == context.Canceled {
				out["wait_result"] = "cancelled"
			}
			return out
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func launchSignal(out object) string {
	// A durable outcome survives the loss of a live probe. This does not
	// prove that the Toolkit binding is still available after reconnect.
	switch out["state"] {
	case "unknown":
		return "unknown"
	case "succeeded", "failed", "rejected", "reviewed":
		if out["state"] == "succeeded" && out["verified"] != false && out["toolkit"] == "ready" {
			return "toolkit_ready"
		}
		return "finished"
	}
	if out["verified"] == false {
		return ""
	}
	switch out["state"] {
	case "waiting_user":
		return "waiting_user"
	case "running":
		if out["toolkit"] == "ready" {
			return "toolkit_ready"
		}
		if out["toolkit"] == "read_failed" {
			return "read_failed"
		}
		r, ok := out["execution"].(rdpterminal.Report)
		if out["action"] == "start_1c" && ok && r.Process != nil && r.Process.State == "running" && r.Process.Window && !r.Process.Dialog {
			return "window_visible"
		}
	}
	return ""
}
