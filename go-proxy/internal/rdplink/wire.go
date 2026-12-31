// Package rdplink carries terminal requests over an authenticated virtual
// channel. It has no network listener, discovery, shell or file system access.
package rdplink

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const (
	confirmedBundle = "confirmed_pair_v1"
	Preface         = "MCPA\x01\x01\x00\x00" // protocol 1, terminal role, reserved
	Version         = 1
	MaxFrame        = 256 << 10
	MinFrame        = 4096
	Slots           = 8
	frameTTL        = 15 * time.Second
)

var (
	ErrProtocol = errors.New("agent_protocol")
	ErrLost     = errors.New("agent_disconnected")
	ErrFull     = errors.New("agent_busy")
	ErrDenied   = errors.New("agent_denied")
	ErrSkipped  = errors.New("not_issued")
)

type Hello struct {
	Role    string   `json:"role"`
	V       int      `json:"version"`
	Limit   int      `json:"limit"`
	Session string   `json:"session"`
	Caps    []string `json:"capabilities"`
}
type Request struct {
	Session string          `json:"session"`
	Seq     uint64          `json:"seq"`
	Method  string          `json:"method"`
	Body    json.RawMessage `json:"body,omitempty"`
}
type Reply struct {
	Seq   uint64          `json:"seq"`
	State string          `json:"state"`
	Body  json.RawMessage `json:"body,omitempty"`
	Code  string          `json:"error,omitempty"`
}
type frameKey struct{}

func FrameLimit(ctx context.Context) int { v, _ := ctx.Value(frameKey{}).(int); return v }
func (l *Link) FrameLimit() int          { return l.hello.Limit }

type Handler func(context.Context, string, json.RawMessage) (json.RawMessage, error)

func Decode(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(v) != nil || dec.Decode(new(any)) != io.EOF {
		return ErrProtocol
	}
	return nil
}
func send(w io.Writer, v any, limit int) error {
	b, e := json.Marshal(v)
	if e != nil || len(b) > limit {
		return ErrProtocol
	}
	return writeAll(w, append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...))
}
func writeAll(w io.Writer, b []byte) error {
	n, e := w.Write(b)
	if e == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return e
}
func receive(r io.Reader, v any, limit int) error {
	var size [4]byte
	if _, e := io.ReadFull(r, size[:]); e != nil {
		return e
	}
	n := binary.BigEndian.Uint32(size[:])
	if n < 2 || n > uint32(limit) {
		return ErrProtocol
	}
	b := make([]byte, n)
	if _, e := io.ReadFull(r, b); e != nil {
		return e
	}
	return Decode(b, v)
}

func validHello(h Hello) bool {
	if h.V != Version || h.Limit < MinFrame || h.Limit > MaxFrame || len(h.Caps) > 32 || !slices.Contains(h.Caps, "status") {
		return false
	}
	for i, s := range h.Caps {
		if s == "" || len(s) > 48 || slices.Contains(h.Caps[:i], s) {
			return false
		}
	}
	return true
}

// Serve is called on the terminal after mutual TLS. One credit bounds both
// memory and the delay before priority work can take the next turn.
func Serve(ctx context.Context, c net.Conn, caps []string, status func() string, handle Handler) error {
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	h := Hello{Role: "terminal", V: Version, Limit: MaxFrame, Caps: caps}
	if !validHello(h) {
		return ErrProtocol
	}
	if e := c.SetDeadline(time.Now().Add(frameTTL)); e != nil {
		return e
	}
	if e := send(c, h, MinFrame); e != nil {
		return e
	}
	var welcome Hello
	if e := receive(c, &welcome, MinFrame); e != nil {
		return e
	}
	if !validHello(welcome) || welcome.Role != "proxy" || !validID(welcome.Session) ||
		slices.Contains(welcome.Caps, confirmedBundle) != slices.Contains(caps, confirmedBundle) {
		return ErrProtocol
	}
	for _, m := range welcome.Caps {
		if !slices.Contains(caps, m) {
			return ErrProtocol
		}
	}
	ctx = context.WithValue(ctx, frameKey{}, welcome.Limit)
	for seq := uint64(1); seq != 0; seq++ {
		if e := c.SetDeadline(time.Now().Add(2 * frameTTL)); e != nil {
			return e
		}
		var req Request
		if e := receive(c, &req, welcome.Limit); e != nil {
			return e
		}
		if req.Seq != seq || req.Session != welcome.Session || !slices.Contains(welcome.Caps, req.Method) {
			return ErrProtocol
		}
		ans := Reply{Seq: seq, State: status()}
		if req.Method != "status" {
			if ans.State != "online" || ctx.Err() != nil {
				ans.Code = "denied"
			} else {
				data, err := handle(ctx, req.Method, req.Body)
				if err != nil {
					// Never echo raw handler errors, payloads, Windows paths or secrets.
					ans.Code = "denied"
				} else {
					ans.Body = data
				}
			}
		}
		ans.State = status()
		if req.Method == "screenshot" && ans.State != "online" {
			ans.Body = nil
			ans.Code = "denied"
		}
		if err := send(c, ans, welcome.Limit); err != nil {
			return err
		}
	}
	return ErrProtocol
}
func validID(s string) bool {
	v, e := uuid.Parse(s)
	return e == nil && v != uuid.Nil && s == v.String()
}

type pending struct {
	ctx    context.Context
	name   string
	body   json.RawMessage
	answer chan Reply
	guard  func() bool
}

type Link struct {
	c             net.Conn
	hello         Hello
	seq           uint64
	control, bulk chan pending
	done          chan struct{}
	state         atomic.Value
	last          atomic.Int64
}

func (l *Link) ID() string                { return l.hello.Session }
func (l *Link) Supports(name string) bool { return slices.Contains(l.hello.Caps, name) }
func (l *Link) State() string {
	select {
	case <-l.done:
		return "offline"
	default:
		return l.state.Load().(string)
	}
}
func (l *Link) Last() time.Time       { return time.UnixMilli(l.last.Load()) }
func (l *Link) Done() <-chan struct{} { return l.done }
func (l *Link) Close()                { l.c.Close() }

// Accept authenticates no one itself. Its caller has already checked the
// client certificate. The generation is always minted by the PC.
func Accept(ctx context.Context, c net.Conn, allowed []string) (*Link, error) {
	if e := c.SetDeadline(time.Now().Add(frameTTL)); e != nil {
		return nil, e
	}
	var h Hello
	if e := receive(c, &h, MinFrame); e != nil {
		return nil, e
	}
	if !validHello(h) || h.Role != "terminal" || h.Session != "" {
		return nil, ErrProtocol
	}
	if slices.Contains(h.Caps, confirmedBundle) != slices.Contains(allowed, confirmedBundle) {
		return nil, ErrDenied
	}
	h.Session = uuid.NewString()
	h.Role = "proxy"
	h.Caps = slices.DeleteFunc(h.Caps, func(m string) bool { return !slices.Contains(allowed, m) })
	if !validHello(h) {
		return nil, ErrDenied
	}
	if err := send(c, h, MinFrame); err != nil {
		return nil, err
	}
	l := &Link{c: c, hello: h, control: make(chan pending, Slots), bulk: make(chan pending, 2), done: make(chan struct{})}
	l.state.Store("connecting")
	if _, err := l.exchange(pending{name: "status"}); err != nil {
		return nil, err
	}
	go l.run(ctx)
	return l, nil
}
func (l *Link) Call(ctx context.Context, name string, body json.RawMessage, bulk bool) (json.RawMessage, error) {
	return l.CallChecked(ctx, name, body, bulk, nil)
}

// CallChecked rechecks the local grant at the head of the queue, before a
// byte of a sensitive request is written to the authenticated stream.
func (l *Link) CallChecked(ctx context.Context, name string, body json.RawMessage, bulk bool, guard func() bool) (json.RawMessage, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !l.Supports(name) || name != "status" && l.State() != "online" {
		return nil, ErrDenied
	}
	if len(body) > l.hello.Limit-256 || (len(body) > 0 && !json.Valid(body)) {
		return nil, ErrProtocol
	}
	p := pending{ctx, name, slices.Clone(body), make(chan Reply, 1), guard}
	ch := l.control
	if bulk {
		ch = l.bulk
	}
	select {
	case <-l.done:
		return nil, ErrLost
	case ch <- p:
	default:
		return nil, ErrFull
	}
	select {
	case <-l.done:
		return nil, ErrLost
	case <-ctx.Done():
		return nil, ctx.Err()
	case out := <-p.answer:
		if out.Code == "local_skip" && out.Seq == 0 {
			return nil, ErrSkipped
		}
		if out.Code != "" {
			return nil, ErrDenied
		}
		return out.Body, nil
	}
}
func (l *Link) exchange(p pending) (Reply, error) {
	var ans Reply
	if e := l.c.SetDeadline(time.Now().Add(frameTTL)); e != nil {
		return ans, e
	}
	l.seq++
	req := Request{l.ID(), l.seq, p.name, p.body}
	if err := send(l.c, req, l.hello.Limit); err != nil {
		return ans, err
	}
	if err := receive(l.c, &ans, l.hello.Limit); err != nil {
		return ans, err
	}
	if ans.Seq != l.seq || (ans.State != "online" && ans.State != "paused") {
		return ans, ErrProtocol
	}
	l.state.Store(ans.State)
	l.last.Store(time.Now().UnixMilli())
	return ans, nil
}
func (l *Link) run(ctx context.Context) {
	defer close(l.done)
	defer l.c.Close()
	stop := context.AfterFunc(ctx, func() { l.c.Close() })
	defer stop()
	heartbeat := time.NewTicker(4 * time.Second)
	defer heartbeat.Stop()
	for ctx.Err() == nil {
		var p pending
		select {
		case p = <-l.control:
		default:
			select {
			case <-ctx.Done():
				return
			case p = <-l.control:
			case p = <-l.bulk:
			case <-heartbeat.C:
				p = pending{name: "status"}
			}
		}
		if p.ctx != nil && p.ctx.Err() != nil {
			clear(p.body)
			continue
		}
		if p.guard != nil && !p.guard() {
			clear(p.body)
			p.answer <- Reply{Code: "local_skip"}
			continue
		}
		out, err := l.exchange(p)
		clear(p.body)
		if err != nil {
			return
		}
		if p.answer != nil {
			p.answer <- out
		}
	}
}
