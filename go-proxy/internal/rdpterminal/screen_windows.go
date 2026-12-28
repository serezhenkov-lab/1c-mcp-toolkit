package rdpterminal

import (
	"context"
	"encoding/json"

	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpshot"
)

func (s *Service) screenshot(ctx context.Context, owner string, stream *rdpshot.Stream, b json.RawMessage, epoch *uint64, current func() bool) (json.RawMessage, error) {
	var q rdpshot.Request
	if rdplink.Decode(b, &q) != nil || !rdpops.ValidID(q.ID) || q.Offset < 0 || !((q.Mode == "desktop" && q.Launch == "") || ((q.Mode == "window" || q.Mode == "dialog") && rdpops.ValidID(q.Launch))) {
		return nil, rdplink.ErrDenied
	}
	if q.Offset == 0 {
		*epoch = s.screenEpoch.Load()
	}
	received := *epoch
	live := func() bool { return s.screenEpoch.Load() == received && current() }
	firstCheck := q.Offset == 0
	return stream.Part(q, rdplink.FrameLimit(ctx), func() bool {
		if firstCheck {
			firstCheck = false
			return live()
		}
		return live() && rdplaunch.ScreenAvailable()
	}, func() ([]byte, string) {
		op, fresh, err := s.log.Reserve(owner, q.ID, "screenshot", rdpops.Hash(owner, "screenshot", q.ID), rdpops.Hash(q.Mode, q.Launch))
		if err != nil || !fresh {
			return nil, "already_requested"
		}
		var p *rdplaunch.Process
		if q.Mode != "desktop" {
			r := s.runtime
			r.mu.Lock()
			j := r.jobs[owner+q.Launch]
			record, e := s.log.Get(owner, q.Launch)
			if e == nil && (record.Kind == "start_1c" || record.Kind == "ensure_toolkit") && !record.Final() && j.owner == owner && j.id == q.Launch {
				p, _ = j.process.(*rdplaunch.Process)
			}
			r.mu.Unlock()
			if p == nil {
				_, _ = s.log.Update(owner, op.ID, rdpops.Rejected)
				return nil, "launch_unavailable"
			}
		}
		data, why := rdplaunch.Capture(ctx, p, q.Mode, live)
		outcome := rdpops.Succeeded
		if why != "" || !live() {
			outcome = rdpops.Failed
		}
		if _, err := s.log.Update(owner, op.ID, outcome); err != nil {
			return nil, "capture_failed"
		}
		return data, why
	})
}
