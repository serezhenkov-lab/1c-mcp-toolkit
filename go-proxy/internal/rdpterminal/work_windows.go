package rdpterminal

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"toolkit-proxy/internal/rdpfiles"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
)

func (s *Service) workStatus(owner string, op rdpops.Operation) (json.RawMessage, error) {
	r := Report{Operation: op}
	if v, ok := s.log.Prepared(owner, op); ok {
		r.Prepared = &v
	}
	return json.Marshal(r)
}
func (s *Service) work(ctx context.Context, owner, m string, b json.RawMessage, live func() bool) (json.RawMessage, error) {
	guard := func() bool { return s.access.Mode == "development" && s.access.Isolated && live() && s.samePolicy() }
	if !guard() {
		return nil, rdplink.ErrDenied
	}
	ctx, cancel := context.WithTimeout(rdpfiles.WithGuard(ctx, guard), 8*time.Second)
	defer cancel()
	if m == "workspace_status" {
		if len(b) > 0 && string(b) != "{}" {
			return nil, rdplink.ErrDenied
		}
		v, e := s.files.Space()
		if e != nil || !guard() {
			return nil, rdplink.ErrDenied
		}
		return json.Marshal(v)
	}
	if m == "find_files" {
		var q rdpfiles.Search
		if rdplink.Decode(b, &q) != nil {
			return nil, rdplink.ErrDenied
		}
		out, e := s.files.Find(ctx, q)
		if e != nil || !guard() {
			return nil, rdplink.ErrDenied
		}
		return json.Marshal(out)
	}
	var p rdpfiles.Preparation
	if rdplink.Decode(b, &p) != nil || !p.Valid(m) {
		return nil, rdplink.ErrDenied
	}
	op, fresh, e := s.log.Reserve(owner, p.ID, m, rdpops.Hash(owner, "prepare", strings.ToLower(p.Target)), p.Fingerprint())
	if e != nil {
		return nil, e
	}
	if !fresh {
		return s.workStatus(owner, op)
	}
	v, e := s.files.Prepare(ctx, m, p)
	if e != nil {
		v = rdpfiles.Prepared{Reason: e.Error()}
		if !v.Valid(m) {
			v.Reason = "file_io"
		}
	}
	updated, e := s.log.CompleteWork(owner, op, v)
	if e != nil {
		return nil, e
	}
	return json.Marshal(Report{Operation: updated, Prepared: &v})
}
