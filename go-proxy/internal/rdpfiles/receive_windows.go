package rdpfiles

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// .job contains the immutable intent, then optionally a single completion
// byte. No target, source path, owner, credentials, or payload is stored.
// A missing draft alone never proves publication. Compare the NTFS object ID
// AND hash before acknowledging a replay, including after process restart.
type record struct {
	Request string
	Target  string
	Source  manifest
	Draft   string
	state   byte
}

const (
	published = 'P'
	expired   = 'X'
)

func (s *Store) restore() error {
	names, err := s.state.names()
	if err != nil {
		return err
	}
	for _, name := range names {
		key, ok := strings.CutSuffix(name, ".job")
		if !ok {
			continue
		}
		if !validHash(key) || len(s.records) >= maxRecords {
			return ErrQuota
		}
		f, err := s.state.read(name)
		if err != nil {
			return ErrUnknown
		}
		data, err := io.ReadAll(io.LimitReader(f, 2048))
		f.Close()
		if err != nil || len(data) == 0 || len(data) >= 2048 {
			return ErrUnknown
		}
		var rec record
		if last := data[len(data)-1]; last == published || last == expired {
			rec.state = last
			data = data[:len(data)-1]
		}
		if decode(data, &rec) != nil || !validHash(rec.Request) || !validHash(rec.Target) || !validHash(rec.Draft) || !rec.Source.valid() {
			return ErrUnknown
		}
		s.records[key] = rec
	}
	s.prune(time.Now())
	return nil
}

func (s *Store) mark(key string, r record, state byte) error {
	f, err := s.state.open(key+".job", editAccess, 0, windows.FILE_OPEN)
	if err != nil {
		return ErrUnknown
	}
	defer f.Close()
	data, _ := json.Marshal(r)
	old, err := io.ReadAll(io.LimitReader(f, 2048))
	if err != nil || !bytes.Equal(old, data) {
		return ErrUnknown
	}
	if _, err = f.Write([]byte{state}); err != nil || f.Sync() != nil {
		return ErrUnknown
	}
	r.state = state
	s.records[key] = r
	return nil
}

func (s *Store) sweep() {
	s.life.RLock()
	defer s.life.RUnlock()
	if s.closed {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(time.Now())
	s.timer.Reset(max(time.Second, min(time.Hour, s.cfg.TempTTL)))
}

// Clean up only a draft still identifiable by its original handle metadata.
// Pending receipts with missing drafts remain reserved until reconciled.
func (s *Store) prune(now time.Time) {
	for key, r := range s.records {
		if r.state == published {
			continue
		}
		f, err := s.state.open(key+".part", editAccess, 0, windows.FILE_OPEN)
		if err != nil {
			continue
		}
		i, err := info(f)
		if err == nil && i.NumberOfLinks == 1 && fileID(i) == r.Draft && (r.state == expired ||
			(now.Sub(time.Unix(0, i.LastWriteTime.Nanoseconds())) >= s.cfg.TempTTL && s.mark(key, r, expired) == nil)) {
			removeByHandle(f)
		}
		f.Close()
	}
}

func (s *Store) space(remaining int64) error {
	free, err := s.free()
	if err != nil || free < uint64(s.cfg.ReserveBytes)+uint64(remaining) {
		return ErrSpace
	}
	return nil
}

func (s *Store) begin(ctx context.Context, key string, r record, name string) error {
	s.prune(time.Now())
	if len(s.records) >= maxRecords {
		return ErrQuota
	}
	quota := s.cfg.MaxTempBytes
	for _, active := range s.records {
		if active.state != 0 {
			continue
		}
		if active.Target == r.Target {
			return ErrConflict
		}
		if active.Source.Size > quota {
			return ErrQuota
		}
		quota -= active.Source.Size
	}
	if r.Source.Size > quota {
		return ErrQuota
	}
	if err := s.space(r.Source.Size); err != nil {
		return err
	}
	if f, err := s.receive.read(name); err == nil {
		f.Close()
		return ErrExists
	} else if err != ErrMissing {
		return err
	}

	if err := permitted(ctx); err != nil {
		return err
	}
	draft, err := s.state.open(key+".part", editAccess, 0, windows.FILE_CREATE)
	if err != nil {
		return err
	}
	defer draft.Close()
	i, err := info(draft)
	if err != nil {
		removeByHandle(draft)
		return ErrIO
	}
	r.Draft = fileID(i)
	receipt, err := s.state.open(key+".job", editAccess, 0, windows.FILE_CREATE)
	if err != nil {
		removeByHandle(draft)
		return ErrIO
	}
	defer receipt.Close()
	data, _ := json.Marshal(r)
	if _, err = receipt.Write(data); err != nil || receipt.Sync() != nil {
		removeByHandle(draft)
		removeByHandle(receipt)
		return ErrIO
	}
	s.records[key] = r
	return nil
}

func complete(m manifest) reply {
	return reply{Offset: m.Size, Hash: m.SHA256, Done: true}
}

func (s *Store) reconcile(ctx context.Context, key string, r record, name string) (reply, error) {
	f, err := s.receive.read(name)
	if err != nil {
		return reply{}, ErrUnknown
	}
	defer f.Close()
	i, err := info(f)
	if err != nil || fileID(i) != r.Draft || sizeOf(i) != r.Source.Size || i.NumberOfLinks != 1 {
		return reply{}, ErrUnknown
	}
	sha, err := hashFile(ctx, f, r.Source.Size)
	if err != nil || sha != r.Source.SHA256 {
		return reply{}, ErrUnknown
	}
	if r.state != published && s.mark(key, r, published) != nil {
		return reply{}, ErrUnknown
	}
	return complete(r.Source), nil
}

func (s *Store) accept(ctx context.Context, owner string, m message) (reply, error) {
	if s.receive == nil {
		return reply{}, ErrDenied
	}
	if m.File.Size > s.cfg.MaxFileBytes {
		return reply{}, ErrQuota
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return reply{}, err
	}
	d, err := info(s.receive.file)
	if err != nil || !s.receive.valid() {
		return reply{}, ErrDenied
	}
	req := m.Request
	key := digest([2]string{owner, req.ID})
	intent := digest([]any{req, fileID(d)})
	r, ok := s.records[key]
	if !ok {
		if m.Step != "begin" {
			return reply{}, ErrConflict
		}
		r = record{Request: intent, Target: digest(strings.ToUpper(req.Target)), Source: m.File}
		if err := s.begin(ctx, key, r, req.Target); err != nil {
			return reply{}, err
		}
		return reply{Hash: checksum(nil)}, nil
	}
	if r.Request != intent || r.state == expired {
		return reply{}, ErrConflict
	}
	if r.Source != m.File {
		return reply{}, ErrChanged
	}
	if r.state == published {
		return s.reconcile(ctx, key, r, req.Target)
	}
	f, err := s.state.open(key+".part", editAccess, 0, windows.FILE_OPEN)
	if err == ErrMissing {
		return s.reconcile(ctx, key, r, req.Target)
	}
	if err != nil {
		return reply{}, err
	}
	defer f.Close()
	i, err := info(f)
	n := sizeOf(i)
	if err != nil || i.NumberOfLinks != 1 || fileID(i) != r.Draft || !m.File.at(n) {
		return reply{}, ErrIntegrity
	}
	if time.Since(time.Unix(0, i.LastWriteTime.Nanoseconds())) >= s.cfg.TempTTL {
		return reply{}, ErrConflict
	}
	switch m.Step {
	case "begin":
		sha, err := hashFile(ctx, f, n)
		return reply{Hash: sha, Offset: n}, err
	case "put":
		if m.Offset != n || checksum(m.Data) != m.Hash || int64(len(m.Data)) != min(ChunkSize, m.File.Size-n) {
			return reply{}, ErrIntegrity
		}
		if err = s.space(m.File.Size - n); err != nil {
			return reply{}, err
		}
		if err = permitted(ctx); err != nil {
			return reply{}, err
		}
		if _, err = f.WriteAt(m.Data, n); err != nil || f.Sync() != nil {
			f.Truncate(n)
			return reply{}, ErrIO
		}
		return reply{Offset: n + int64(len(m.Data)), Hash: m.Hash}, nil
	case "commit":
		if n != m.File.Size {
			return reply{}, ErrIntegrity
		}
		sha, err := hashFile(ctx, f, n)
		if err != nil {
			return reply{}, err
		}
		if sha != r.Source.SHA256 {
			return reply{}, ErrIntegrity
		}
		if err = s.space(0); err != nil {
			return reply{}, err
		}
		i, err = info(f)
		if err != nil || fileID(i) != r.Draft || i.NumberOfLinks != 1 || sizeOf(i) != n {
			return reply{}, ErrIntegrity
		}
		if err = permitted(ctx); err != nil {
			return reply{}, err
		}
		if err = s.receive.publish(f, req.Target); err != nil {
			return reply{}, err
		}
		if err = s.mark(key, r, published); err != nil {
			return reply{}, ErrUnknown
		}
		return complete(m.File), nil
	}
	return reply{}, ErrProtocol
}
