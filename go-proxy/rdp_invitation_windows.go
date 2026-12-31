package main

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/google/uuid"
	"toolkit-proxy/internal/rdplink"
)

type invitationKey struct{}

func isInvitation(ctx context.Context) bool { return ctx.Value(invitationKey{}) != nil }

// No invitation object contains a password. The board accepts at most one
// waiting stream per mstsc and two in total. Slots include TLS handshakes.
type invitationBoard struct {
	mu     sync.Mutex
	active map[pluginTag]*waitingInvitation
	window time.Time
	starts int
}
type waitingInvitation struct {
	id, label string
	until     time.Time
	submit    chan invitationInput
	closed    chan struct{}
}
type invitationInput struct {
	name, code string
	result     chan error
	ctx        context.Context
}

func (b *invitationBoard) acquire(tag pluginTag, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active == nil {
		b.active = make(map[pluginTag]*waitingInvitation)
	}
	if _, ok := b.active[tag]; ok || len(b.active) >= 2 || tag == (pluginTag{}) {
		return false
	}
	if !now.Before(b.window) {
		b.starts = 0
		b.window = now.Add(time.Minute)
	}
	if b.starts >= 8 {
		return false
	}
	b.starts++
	b.active[tag] = nil
	return true
}
func (b *invitationBoard) release(tag pluginTag) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if w := b.active[tag]; w != nil {
		close(w.closed)
	}
	delete(b.active, tag)
}
func (b *invitationBoard) list() []object {
	b.mu.Lock()
	defer b.mu.Unlock()
	rows := []object{}
	for _, w := range b.active {
		if w != nil && time.Now().Before(w.until) {
			rows = append(rows, object{"id": w.id, "label": w.label, "expires_ms": w.until.UnixMilli()})
		}
	}
	return rows
}
func (b *invitationBoard) submit(ctx context.Context, id, name, code string) error {
	b.mu.Lock()
	var current *waitingInvitation
	for _, w := range b.active {
		if w != nil && w.id == id {
			current = w
			break
		}
	}
	b.mu.Unlock()
	if current == nil || !time.Now().Before(current.until) {
		return rdplink.ErrExpired
	}
	answer := make(chan error, 1)
	select {
	case current.submit <- invitationInput{name, code, answer, ctx}:
	case <-current.closed:
		return rdplink.ErrExpired
	case <-ctx.Done():
		return rdplink.ErrLost
	case <-time.After(time.Second):
		return rdplink.ErrFull
	}
	select {
	case e := <-answer:
		return e
	case <-ctx.Done():
		return rdplink.ErrUncertain
	}
}
func (h *agentHub) acceptInvitation(ctx context.Context, c net.Conn, tag pluginTag) {
	b := &h.invites
	if !b.acquire(tag, time.Now()) {
		return
	}
	defer b.release(tag)
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	shutdown := context.AfterFunc(h.ctx, func() { c.Close() })
	defer shutdown()
	pair, e := h.profile.OpenPair(ctx, c, nil, false)
	if e != nil {
		return
	}
	if pair.Recovery() {
		_ = pair.AnswerSaved(h.paired)
		return
	}
	w := &waitingInvitation{uuid.NewString(), pair.Label(), pair.Until(), make(chan invitationInput), make(chan struct{})}
	b.mu.Lock()
	for _, other := range b.active {
		if other != nil && other.label == w.label {
			b.mu.Unlock()
			return
		}
	}
	b.active[tag] = w
	b.mu.Unlock()
	expiry := time.NewTimer(time.Until(w.until))
	defer expiry.Stop()
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for !pair.Ended() {
		select {
		case <-ctx.Done():
			return
		case <-h.ctx.Done():
			return
		case <-expiry.C:
			return
		case <-tick.C:
			if pair.Ping() != nil {
				return
			}
		case req := <-w.submit:
			err := pair.Confirm(req.ctx, req.name, req.code, h.addPair)
			req.result <- err
			if err != rdplink.ErrCode && err != rdplink.ErrDenied {
				return
			}
		}
	}
}
