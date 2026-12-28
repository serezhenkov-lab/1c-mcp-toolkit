package rdpfiles

import (
	"context"
	"github.com/google/uuid"
	"golang.org/x/sys/windows"
	"io"
	"strings"
	"toolkit-proxy/internal/rdpreport"
)

// The manifest is never selected from the exchange area. Refuse aliases,
// hard links and reparse points on every live reload, not just at startup.
func ReadReportPolicy(dir string) ([]byte, error) {
	if !localPath(dir) {
		return nil, ErrDenied
	}
	d, e := openDirectory(dir)
	if e != nil {
		return nil, ErrDenied
	}
	defer d.file.Close()
	f, e := d.read("policy.json")
	if e != nil {
		return nil, ErrDenied
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, 16385))
	if e != nil || len(b) > 16384 {
		return nil, ErrDenied
	}
	return b, nil
}

// Only the local policy selects the dependency. Read once through a pinned
// handle and process precisely the bytes verified, never reopen by path.
func (s *Store) ReportInput(name, expected string) ([]byte, error) {
	s.life.RLock()
	defer s.life.RUnlock()
	if s.closed || s.receive == nil || s.send == nil || !allowed(name, false) || !strings.HasSuffix(name, ".csv") || !validHash(expected) {
		return nil, ErrDenied
	}
	f, e := s.receive.read(name)
	if e != nil {
		return nil, ErrMissing
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, min(s.cfg.MaxFileBytes, rdpreport.MaxBytes)+1))
	if e != nil || len(b) > rdpreport.MaxBytes || int64(len(b)) > s.cfg.MaxFileBytes || checksum(b) != expected {
		return nil, ErrIntegrity
	}
	return b, nil
}

// An unlisted private draft and a no-replace rename keep incomplete results
// out of the download area. Never resolve a filename from report parameters.
func (s *Store) PublishReport(ctx context.Context, id string, data []byte) error {
	s.life.RLock()
	defer s.life.RUnlock()
	u, e := uuid.Parse(id)
	if e != nil || u.Version() != 7 || u.String() != id || s.closed || s.send == nil || len(data) > rdpreport.MaxBytes || int64(len(data)) > min(s.cfg.MaxFileBytes, s.cfg.MaxTempBytes) {
		return ErrDenied
	}
	if e = permitted(ctx); e != nil {
		return e
	}
	free, e := s.send.freeBytes()
	if e != nil || free < uint64(s.cfg.ReserveBytes)+uint64(len(data)) {
		return ErrSpace
	}
	draft, e := s.send.open(".report-"+id+".tmp", editAccess, 0, windows.FILE_CREATE)
	if e != nil {
		return ErrIO
	}
	published := false
	defer func() {
		if !published {
			removeByHandle(draft)
		}
		draft.Close()
	}()
	if n, e := draft.Write(data); e != nil || n != len(data) || draft.Sync() != nil {
		return ErrIO
	}
	if e = permitted(ctx); e != nil {
		return e
	}
	if e = s.send.publish(draft, "report-"+id+".csv"); e != nil {
		return e
	}
	published = true
	return nil
}
