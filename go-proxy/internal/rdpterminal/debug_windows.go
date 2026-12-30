package rdpterminal

import (
	"context"
	"encoding/json"

	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
)

// Private to the authenticated agent link. Do not embed in a launch receipt,
// MCP schema or journal. The port and session number are assertions by the
// registered form, never a choice of endpoint or process.
type DebugRequest struct {
	LaunchID string `json:"launch_id"`
	Channel  string `json:"channel"`
	Number   int    `json:"number"`
	Port     int    `json:"port"`
}

type DebugIdentity = rdplaunch.DebugIdentity

type debugProcess interface {
	process
	DebugIdentity(context.Context, int, int) (DebugIdentity, error)
}

func (r *runtime) debugProcess(owner string, q DebugRequest) debugProcess {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[owner+q.LaunchID]
	if j.owner != owner || j.id != q.LaunchID || j.debugChannel != q.Channel {
		return nil
	}
	op, err := r.log.Get(owner, q.LaunchID)
	if err != nil || op.Kind != "ensure_toolkit" || op.State != rdpops.Running {
		return nil
	}
	p, _ := j.process.(debugProcess)
	return p
}

func (r *runtime) debugIdentity(ctx context.Context, owner string, b json.RawMessage, live func() bool) (json.RawMessage, error) {
	var q DebugRequest
	if rdplink.Decode(b, &q) != nil || !rdpops.ValidID(q.LaunchID) || q.Channel == "" ||
		q.Port < 1024 || q.Port > 65535 || q.Number <= 0 || q.Number > 2147483647 || ctx.Err() != nil || !live() {
		return nil, rdplink.ErrDenied
	}
	p := r.debugProcess(owner, q)
	if p == nil {
		return nil, rdplink.ErrDenied
	}
	// Do not hold the runtime lock across an HTTP exchange. The process
	// watcher must remain free to reap either child and invalidate the job.
	id, err := p.DebugIdentity(ctx, q.Number, q.Port)
	if err != nil || ctx.Err() != nil || !live() || r.debugProcess(owner, q) != p {
		return nil, rdplink.ErrDenied
	}
	return json.Marshal(id)
}
