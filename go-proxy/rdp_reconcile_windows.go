package main

import (
	"context"
	"slices"
	"time"

	"toolkit-proxy/internal/rdpops"
)

// A background receipt check never launches, reads a database, resolves
// credentials or resumes a transfer. Ambiguous sessions require an explicit
// status request from the operator. Cap work per pass to protect live calls.
func (h *agentHub) reconcile() {
	tick := time.NewTicker(4 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-tick.C:
		}
		for _, t := range h.terminals {
			if h.ctx.Err() != nil {
				return
			}
			t.pollReceipts()
		}
	}
}
func (t *agentTerminal) pollReceipts() {
	if !t.authorized() {
		return
	}
	owner := t.peer.PairID()
	t.mu.Lock()
	if len(t.jobs) > 512 {
		for id, j := range t.jobs {
			if j.busy {
				continue
			}
			v, err := t.hub.ledger.Get(owner, id)
			if err == rdpops.ErrNotFound || err == nil && v.Final() && time.Since(time.UnixMilli(v.Updated)) > 10*time.Minute {
				delete(t.jobs, id)
			}
		}
	}
	var s *agentSession
	if len(t.sessions) == 1 {
		for _, v := range t.sessions {
			s = v
		}
	}
	t.mu.Unlock()
	if s == nil || t.current(s.link.ID(), "task_status") != s {
		return
	}
	rows, err := t.hub.ledger.Pending(owner)
	if err != nil {
		return
	}
	candidates := rows[:0]
	for _, op := range rows {
		if op.Kind == "screenshot" || op.State == rdpops.Starting || op.Kind == "upload" || op.Kind == "download" || !slices.Contains(t.caps, op.Kind) || !s.link.Supports(op.Kind) {
			continue
		}
		candidates = append(candidates, op)
	}
	if len(candidates) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(t.hub.ctx, 2*time.Second)
	defer cancel()
	start := int(time.Now().Unix() / 4 * 5 % int64(len(candidates)))
	for i := 0; i < min(len(candidates), 5) && ctx.Err() == nil; i++ {
		op := candidates[(start+i)%len(candidates)]
		t.refreshStatus(ctx, s, op, false, nil)
	}
}
