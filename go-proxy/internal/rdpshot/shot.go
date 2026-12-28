// Package rdpshot carries one bounded PNG over the authenticated agent link.
// No part of a frame is a file or a durable operation receipt.
package rdpshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/png"
	"sync"
	"time"

	"toolkit-proxy/internal/rdplink"
)

const (
	MaxBytes  = 8 << 20
	MaxPixels = 12 << 20
	Lifetime  = 30 * time.Second
)

func Size(w, h int) bool  { return w > 0 && h > 0 && w <= 16384 && h <= 16384 && w*h <= MaxPixels }
func chunk(limit int) int { return min(128<<10, (limit-1024)/4*3) }

type Request struct {
	ID     string `json:"request_id"`
	Mode   string `json:"mode"`
	Launch string `json:"launch_id,omitempty"`
	Offset int    `json:"offset"`
}
type Part struct {
	ID      string `json:"request_id"`
	Offset  int    `json:"offset"`
	Total   int    `json:"total"`
	Sum     string `json:"sha256"`
	Data    []byte `json:"data,omitempty"`
	Failure string `json:"failure,omitempty"`
}

func digest(data []byte) string { s := sha256.Sum256(data); return hex.EncodeToString(s[:]) }
func valid(data []byte) bool {
	if len(data) == 0 || len(data) > MaxBytes {
		return false
	}
	cfg, e := png.DecodeConfig(bytes.NewReader(data))
	if e != nil || !Size(cfg.Width, cfg.Height) {
		return false
	}
	r := bytes.NewReader(data)
	_, e = png.Decode(r)
	return e == nil && r.Len() == 0
}

// Each authenticated connection has at most one active frame. No retry
// resumes the buffer, and an abandoned pull expires even on a live link.
type Stream struct {
	mu    sync.Mutex
	next  Request
	data  []byte
	sum   string
	until time.Time
	timer *time.Timer
}

func (s *Stream) drop() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	clear(s.data)
	s.data = nil
	s.next = Request{}
	s.sum = ""
}
func (s *Stream) Close() { s.mu.Lock(); defer s.mu.Unlock(); s.drop() }
func (s *Stream) Part(q Request, limit int, live func() bool, capture func() ([]byte, string)) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	deny := func() (json.RawMessage, error) { s.drop(); return nil, rdplink.ErrDenied }
	if !live() || q.ID == "" || limit < rdplink.MinFrame || limit > rdplink.MaxFrame {
		return deny()
	}
	if q.Offset == 0 {
		if s.data != nil && time.Now().Before(s.until) {
			return json.Marshal(Part{ID: q.ID, Failure: "capture_busy"})
		}
		s.drop()
		s.until = time.Now().Add(Lifetime)
		data, code := capture()
		if code != "" || len(data) == 0 || len(data) > MaxBytes {
			clear(data)
			if code == "" {
				code = "frame_limit"
			}
			return json.Marshal(Part{ID: q.ID, Failure: code})
		}
		s.next = q
		s.data = data
		s.sum = digest(data)
		deadline := s.until
		s.timer = time.AfterFunc(time.Until(deadline), func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.until == deadline {
				s.drop()
			}
		})
	}
	if q != s.next || len(s.data) == 0 || !live() || !time.Now().Before(s.until) {
		return deny()
	}
	end := min(q.Offset+chunk(limit), len(s.data))
	raw, e := json.Marshal(Part{ID: q.ID, Offset: q.Offset, Total: len(s.data), Sum: s.sum, Data: s.data[q.Offset:end]})
	s.next.Offset = end
	if end == len(s.data) {
		s.drop()
	}
	if e != nil || !live() {
		return deny()
	}
	return raw, nil
}

type Pull func(context.Context, json.RawMessage) (json.RawMessage, error)

func Receive(ctx context.Context, q Request, limit int, live func() bool, pull Pull) ([]byte, error) {
	if limit < rdplink.MinFrame || limit > rdplink.MaxFrame || q.Offset != 0 {
		return nil, rdplink.ErrProtocol
	}
	ctx, cancel := context.WithTimeout(ctx, Lifetime)
	defer cancel()
	var data []byte
	var sum string
	for {
		if ctx.Err() != nil || !live() {
			return nil, rdplink.ErrDenied
		}
		raw, _ := json.Marshal(q)
		body, err := pull(ctx, raw)
		if err != nil || ctx.Err() != nil || !live() {
			return nil, rdplink.ErrLost
		}
		var part Part
		if rdplink.Decode(body, &part) != nil || part.ID != q.ID || part.Offset != q.Offset {
			return nil, rdplink.ErrProtocol
		}
		if part.Failure != "" {
			switch part.Failure {
			case "desktop_unavailable", "window_unavailable", "dialog_unavailable", "ambiguous_window", "launch_unavailable", "capture_busy", "frame_limit", "capture_failed", "already_requested":
				return nil, errors.New(part.Failure)
			}
			return nil, rdplink.ErrProtocol
		}
		if part.Total <= 0 || part.Total > MaxBytes || len(part.Sum) != 64 || len(part.Data) == 0 || len(part.Data) != min(chunk(limit), part.Total-q.Offset) {
			return nil, rdplink.ErrProtocol
		}
		if data == nil {
			data = make([]byte, 0, part.Total)
			sum = part.Sum
		}
		if cap(data) != part.Total || sum != part.Sum {
			return nil, rdplink.ErrProtocol
		}
		data = append(data, part.Data...)
		q.Offset = len(data)
		if len(data) == part.Total {
			break
		}
	}
	if digest(data) != sum || !valid(data) {
		return nil, rdplink.ErrProtocol
	}
	if ctx.Err() != nil || !live() {
		return nil, rdplink.ErrDenied
	}
	return data, nil
}
