package rdpfiles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"unicode/utf8"
)

// Call sends one message over the authorized file capability. Each reply
// permits at most one more chunk, leaving room for higher-priority requests.
type Call func(context.Context, json.RawMessage) (json.RawMessage, error)

type guardKey struct{}

// WithGuard lets the authenticated transport recheck a pause, revocation or
// changed session immediately before a local effect, including after hashing.
// The check must not call back into Store.
func WithGuard(ctx context.Context, check func() bool) context.Context {
	return context.WithValue(ctx, guardKey{}, check)
}

func permitted(ctx context.Context) error {
	if check, ok := ctx.Value(guardKey{}).(func() bool); ok && (check == nil || !check()) {
		return ErrInterrupted
	}
	return ctx.Err()
}

const wireLimit = 240 << 10 // leaves space for the outer envelope in a 256 KiB frame

type manifest struct {
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	Identity string `json:"identity"`
}

type message struct {
	Request Request  `json:"request"`
	Step    string   `json:"step"`
	File    manifest `json:"file"`
	Offset  int64    `json:"offset,omitempty"`
	Data    []byte   `json:"data,omitempty"`
	Hash    string   `json:"hash,omitempty"`
}

type reply struct {
	View   Result   `json:"view,omitempty"`
	File   manifest `json:"file,omitempty"`
	Offset int64    `json:"offset,omitempty"`
	Data   []byte   `json:"data,omitempty"`
	Hash   string   `json:"hash,omitempty"`
	Done   bool     `json:"done,omitempty"`
	Error  string   `json:"error,omitempty"`
}

func validHash(h string) bool {
	if len(h) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil
}

func (m manifest) valid() bool {
	return m.Size >= 0 && validHash(m.SHA256) && validHash(m.Identity)
}

func (m manifest) at(offset int64) bool {
	return offset >= 0 && offset <= m.Size && (offset%ChunkSize == 0 || offset == m.Size)
}

func (m message) valid() bool {
	if !m.Request.valid() {
		return false
	}
	idle := m.File == (manifest{}) && m.Offset == 0 && len(m.Data) == 0 && m.Hash == ""
	switch m.Step {
	case "view":
		return (m.Request.Op == "list" || m.Request.Op == "read") && idle
	case "stat":
		return m.Request.Op == "download" && idle
	}
	if !m.File.valid() || !m.File.at(m.Offset) {
		return false
	}
	switch m.Step {
	case "check", "get":
		return m.Request.Op == "download" && len(m.Data) == 0 && m.Hash == "" && (m.Step == "check" || m.Offset < m.File.Size)
	case "begin", "commit":
		return m.Request.Op == "upload" && len(m.Data) == 0 && m.Hash == "" && m.Offset == 0
	case "put":
		return m.Request.Op == "upload" && m.Offset < m.File.Size && int64(len(m.Data)) == min(ChunkSize, m.File.Size-m.Offset) && validHash(m.Hash)
	}
	return false
}

func decode(raw json.RawMessage, v any) error {
	if len(raw) > wireLimit || !utf8.Valid(raw) {
		return ErrProtocol
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return ErrProtocol
	}
	return nil
}

// Inspect returns metadata for authorization, never transfer bytes.
func Inspect(raw json.RawMessage) (Request, bool, error) {
	var m message
	if decode(raw, &m) != nil || !m.valid() {
		return Request{}, false, ErrProtocol
	}
	return m.Request, m.Step == "commit", nil
}

func Operation(raw json.RawMessage) (string, error) {
	r, _, err := Inspect(raw)
	return r.Op, err
}

func safeError(code string) error {
	for _, err := range []error{ErrDenied, ErrMissing, ErrIO, ErrSpace, ErrQuota, ErrExists, ErrChanged, ErrConflict, ErrIntegrity, ErrUnknown, ErrProtocol, ErrInterrupted} {
		if err.Error() == code {
			return err
		}
	}
	return ErrInterrupted
}

func validOwner(owner string) bool {
	return owner != "" && len(owner) <= 1024 && utf8.ValidString(owner)
}

// Handle receives one authenticated remote request. Preserve typed, sanitized
// file errors in the file protocol even if the transport masks handler errors.
func (s *Store) Handle(ctx context.Context, owner string, raw json.RawMessage) (json.RawMessage, error) {
	var m message
	if !validOwner(owner) || decode(raw, &m) != nil || !m.valid() {
		return nil, ErrProtocol
	}
	out, err := s.local(ctx, owner, m)
	if err == nil && (m.Step == "view" || m.Step == "get" || m.Step == "stat" || m.Step == "check") {
		err = permitted(ctx)
	}
	if err != nil {
		out = reply{Error: safeError(err.Error()).Error()}
	}
	b, err := json.Marshal(out)
	if err != nil || len(b) > wireLimit {
		return nil, ErrProtocol
	}
	return b, nil
}

func (s *Store) local(ctx context.Context, owner string, m message) (reply, error) {
	s.life.RLock()
	defer s.life.RUnlock()
	if s.closed {
		return reply{}, ErrDenied
	}
	if err := permitted(ctx); err != nil {
		return reply{}, err
	}
	switch m.Step {
	case "view":
		if m.Request.Op == "read" {
			r, err := s.readLog(m.Request)
			return reply{View: r}, err
		}
		r, err := s.list(ctx, m.Request)
		return reply{View: r}, err
	case "stat", "get", "check":
		return s.source(ctx, m)
	default:
		return s.accept(ctx, owner, m)
	}
}

func remote(ctx context.Context, call Call, m message) (reply, error) {
	if err := ctx.Err(); err != nil {
		return reply{}, err
	}
	b, err := json.Marshal(m)
	if err != nil || len(b) > wireLimit {
		return reply{}, ErrProtocol
	}
	raw, err := call(ctx, b)
	if err == ErrInterrupted {
		return reply{}, ErrInterrupted
	}
	if e := ctx.Err(); e != nil {
		return reply{}, e
	}
	if err != nil {
		return reply{}, safeError(err.Error())
	}
	var out reply
	if decode(raw, &out) != nil {
		return reply{}, ErrProtocol
	}
	if out.Error != "" {
		return reply{}, safeError(out.Error)
	}
	return out, nil
}

func (r Request) validView(v Result) bool {
	if v.Size < 0 || v.Offset < 0 || v.Offset > v.Size || v.More != (v.Offset < v.Size) || v.Target != "" || v.SHA256 != "" {
		return false
	}
	limit := r.Limit
	if r.Op == "read" {
		if limit == 0 {
			limit = MaxRead
		}
		return v.Size <= maxLog && len(v.Files) == 0 && len(v.Text) <= limit && v.Offset == r.Offset+int64(len(v.Text)) &&
			(!v.More || len(v.Text) > 0) && !unsafeLog.MatchString(v.Text)
	}
	if limit == 0 {
		limit = MaxList
	}
	if v.Text != "" || v.Size > maxDirectory || len(v.Files) > limit || v.Offset != min(v.Size, r.Offset+int64(len(v.Files))) {
		return false
	}
	for _, e := range v.Files {
		if e.Size < 0 || !allowed(e.Name, r.Root == "logs") {
			return false
		}
	}
	return true
}

// Run executes a list/read or a resumable transfer. The progress callback sees
// only metadata after the receiver acknowledges a checked prefix or chunk.
func (s *Store) Run(ctx context.Context, owner string, r Request, call Call, progress func(Result)) (Result, error) {
	if !validOwner(owner) || call == nil || !r.valid() {
		return Result{}, ErrDenied
	}
	s.life.RLock()
	closed := s.closed
	s.life.RUnlock()
	if closed {
		return Result{}, ErrDenied
	}
	if r.Op == "list" || r.Op == "read" {
		out, err := remote(ctx, call, message{Step: "view", Request: r})
		if err != nil {
			return Result{}, err
		}
		if !r.validView(out.View) {
			return Result{}, ErrProtocol
		}
		return out.View, nil
	}
	send := func(m message) (reply, error) { return s.local(ctx, owner, m) }
	receive := func(m message) (reply, error) { return remote(ctx, call, m) }
	if r.Op == "download" {
		send, receive = receive, send
	}
	start, err := send(message{Step: "stat", Request: r})
	if err != nil {
		return Result{}, err
	}
	file := start.File
	if !file.valid() {
		return Result{}, ErrProtocol
	}
	if file.Size > s.cfg.MaxFileBytes {
		return Result{}, ErrQuota
	}
	begin, err := receive(message{Step: "begin", Request: r, File: file})
	if err != nil {
		return Result{}, err
	}
	if !file.at(begin.Offset) || !validHash(begin.Hash) {
		return Result{}, ErrProtocol
	}
	result := Result{Target: r.Target, Size: file.Size, SHA256: file.SHA256, Offset: begin.Offset, More: true}
	if begin.Done {
		if begin.Offset != file.Size || begin.Hash != file.SHA256 {
			return Result{}, ErrIntegrity
		}
		result.More = false
		return result, nil
	}
	if begin.Offset != 0 {
		check, err := send(message{Step: "check", Request: r, File: file, Offset: begin.Offset})
		if err != nil {
			return Result{}, err
		}
		if check.Hash != begin.Hash {
			return Result{}, ErrIntegrity
		}
	}
	if progress != nil {
		progress(result)
	}
	for result.Offset < file.Size {
		m := message{Request: r, File: file, Offset: result.Offset, Step: "get"}
		block, err := send(m)
		if err != nil {
			return result, err
		}
		if int64(len(block.Data)) != min(ChunkSize, file.Size-result.Offset) || checksum(block.Data) != block.Hash {
			return result, ErrIntegrity
		}
		m.Step, m.Hash, m.Data = "put", block.Hash, block.Data
		ack, err := receive(m)
		if err != nil {
			return result, err
		}
		if ack.Offset != result.Offset+int64(len(block.Data)) || ack.Hash != block.Hash {
			return result, ErrIntegrity
		}
		result.Offset = ack.Offset
		if progress != nil {
			progress(result)
		}
	}
	check, err := send(message{Step: "check", Request: r, File: file, Offset: file.Size})
	if err != nil {
		return result, err
	}
	if check.Hash != file.SHA256 {
		return result, ErrChanged
	}
	end, err := receive(message{Step: "commit", Request: r, File: file})
	if err != nil {
		return result, err
	}
	if !end.Done || end.Hash != file.SHA256 || end.Offset != file.Size {
		return result, ErrUnknown
	}
	result.More = false
	return result, nil
}

func checksum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hashFile(ctx context.Context, f *os.File, n int64) (string, error) {
	h := sha256.New()
	buf := make([]byte, ChunkSize)
	for off := int64(0); off < n; {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		size := min(n-off, ChunkSize)
		if _, err := f.ReadAt(buf[:size], off); err != nil {
			return "", ErrIO
		}
		h.Write(buf[:size])
		off += size
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Store) source(ctx context.Context, m message) (reply, error) {
	f, err := s.send.read(m.Request.Source)
	if err != nil {
		return reply{}, err
	}
	defer f.Close()
	i, err := info(f)
	if err != nil || i.NumberOfLinks != 1 {
		return reply{}, ErrDenied
	}
	size := sizeOf(i)
	if size < 0 || size > s.cfg.MaxFileBytes {
		return reply{}, ErrQuota
	}
	identity := digest([]any{fileID(i), i.LastWriteTime})
	if m.Step == "stat" {
		sha, err := hashFile(ctx, f, size)
		return reply{File: manifest{size, sha, identity}}, err
	}
	if size != m.File.Size || identity != m.File.Identity || !m.File.at(m.Offset) {
		return reply{}, ErrChanged
	}
	if m.Step == "check" {
		sha, err := hashFile(ctx, f, m.Offset)
		return reply{Hash: sha}, err
	}
	data := make([]byte, min(ChunkSize, size-m.Offset))
	if _, err = f.ReadAt(data, m.Offset); err != nil {
		return reply{}, ErrIO
	}
	return reply{Data: data, Hash: checksum(data)}, nil
}
