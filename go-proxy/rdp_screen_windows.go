package main

import (
	"context"
	"encoding/json"

	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpshot"
)

func (t *agentTerminal) screenshot(ctx context.Context, s *agentSession, a agentArgs, image *[]byte) object {
	owner := t.peer.PairID()
	op, fresh, err := t.hub.ledger.Reserve(owner, a.ID, "screenshot", rdpops.Hash(owner, "screenshot", a.ID), rdpops.Hash("screenshot", a.Session, a.Mode, a.LaunchID))
	if err != nil {
		return failure(err.Error())
	}
	if !fresh {
		return t.output(op)
	}
	live := func() bool { return ctx.Err() == nil && t.current(a.Session, "screenshot") == s }
	q := rdpshot.Request{ID: a.ID, Mode: a.Mode, Launch: a.LaunchID}
	data, err := rdpshot.Receive(ctx, q, s.link.FrameLimit(), live, func(ctx context.Context, b json.RawMessage) (json.RawMessage, error) {
		return s.link.CallChecked(ctx, "screenshot", b, true, live)
	})
	if err != nil || !live() {
		_, _ = t.hub.ledger.Update(owner, a.ID, rdpops.Failed)
		if err != nil {
			return failure(err.Error())
		}
		return failure("stale_or_unavailable_session")
	}
	op, err = t.hub.ledger.Update(owner, a.ID, rdpops.Succeeded)
	if err != nil || !live() {
		return failure("image_unavailable")
	}
	*image = data
	result := t.output(op)
	result["size"] = len(data)
	return result
}
