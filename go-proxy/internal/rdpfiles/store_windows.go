// Package rdpfiles exchanges 1C artifacts between dedicated local directories.
// The caller authenticates the pair and owner and authorizes every action,
// including every chunk. Only Request and Result belong at the MCP boundary.
package rdpfiles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/windows"
)

const (
	ChunkSize    = 128 << 10
	MaxRead      = 16 << 10
	MaxList      = 100
	maxLog       = 8 << 20
	maxDirectory = 10000
	maxRecords   = 4096
)

var (
	ErrDenied      = errors.New("file_denied")
	ErrMissing     = errors.New("file_unavailable")
	ErrIO          = errors.New("file_io")
	ErrSpace       = errors.New("file_space")
	ErrQuota       = errors.New("file_quota")
	ErrExists      = errors.New("file_exists")
	ErrChanged     = errors.New("file_changed")
	ErrConflict    = errors.New("file_conflict")
	ErrIntegrity   = errors.New("file_integrity")
	ErrProtocol    = errors.New("file_protocol")
	ErrUnknown     = errors.New("file_unknown")
	ErrInterrupted = errors.New("file_interrupted")
)

// Configure disjoint existing local NTFS directories. Empty roots are disabled.
// State, if set, is the parent for a private state directory on the same volume
// as Receive. Protected must include trusted executables, scripts and profiles.
type Config struct {
	Send, Receive, Logs, State               string
	Protected                                []string
	MaxFileBytes, MaxTempBytes, ReserveBytes int64
	TempTTL                                  time.Duration
}

type Store struct {
	life                       sync.RWMutex
	closed                     bool
	cfg                        Config
	send, receive, logs, state *directory
	lock                       *os.File
	listMu                     sync.Mutex
	mu                         sync.Mutex // receiver only, never held over a callback
	records                    map[string]record
	free                       func() (uint64, error)
	timer                      *time.Timer
}

// Request addresses a single leaf. Offset/Limit are in bytes for read, entries
// for list. ID is the stable operation ID, scoped to the authenticated owner.
type Request struct {
	Op     string `json:"op"`
	ID     string `json:"id,omitempty"`
	Source string `json:"source,omitempty"`
	Target string `json:"target,omitempty"`
	Root   string `json:"root,omitempty"`
	Offset int64  `json:"offset,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

type Entry struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// Offset is the next page, text byte, or acknowledged transfer byte. Only
// explicitly requested log fragments can set Text. File bodies stay internal.
type Result struct {
	Size   int64   `json:"size"`
	Offset int64   `json:"offset"`
	SHA256 string  `json:"sha256,omitempty"`
	Target string  `json:"target,omitempty"`
	Text   string  `json:"text,omitempty"`
	More   bool    `json:"more"`
	Files  []Entry `json:"files,omitempty"`
}

func Open(c Config) (*Store, error) {
	if c.MaxFileBytes < 0 || c.MaxTempBytes < 0 || c.ReserveBytes < 0 || c.TempTTL < 0 {
		return nil, ErrDenied
	}
	if c.MaxFileBytes == 0 {
		c.MaxFileBytes = 1 << 30
	}
	if c.MaxTempBytes == 0 {
		c.MaxTempBytes = 2 << 30
	}
	if c.ReserveBytes == 0 {
		c.ReserveBytes = 32 << 20
	}
	if c.TempTTL == 0 {
		c.TempTTL = 24 * time.Hour
	}
	s := &Store{cfg: c, records: make(map[string]record)}
	paths := []string{c.Send, c.Receive, c.Logs, c.State}
	for i, path := range paths {
		if path == "" {
			continue
		}
		if !localPath(path) {
			return nil, ErrDenied
		}
		for _, other := range append(paths[:i:i], c.Protected...) {
			if other == "" {
				continue
			}
			if !localPath(other) || overlap(path, other) {
				return nil, ErrDenied
			}
		}
	}
	for i, dir := range []**directory{&s.send, &s.receive, &s.logs} {
		if paths[i] != "" {
			d, err := openDirectory(paths[i])
			if err != nil {
				s.Close()
				return nil, err
			}
			*dir = d
		}
	}
	if s.receive != nil {
		if err := s.initState(); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

func overlap(a, b string) bool {
	a = strings.ToUpper(a) + "\\"
	b = strings.ToUpper(b) + "\\"
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

func (s *Store) initState() error {
	parent := s.receive
	if s.cfg.State != "" {
		if !strings.EqualFold(s.cfg.State[:2], s.cfg.Receive[:2]) {
			return ErrDenied
		}
		d, err := openDirectory(s.cfg.State)
		if err != nil {
			return err
		}
		defer d.file.Close()
		parent = d
	}
	var err error
	s.state, err = privateDirectory(parent)
	if err != nil {
		return err
	}
	s.lock, err = s.state.open("store.lock", editAccess, 0, windows.FILE_OPEN_IF)
	if err != nil {
		return err
	}
	s.free = s.state.freeBytes
	if err = s.restore(); err != nil {
		return err
	}
	s.life.Lock()
	s.timer = time.AfterFunc(max(time.Second, min(s.cfg.TempTTL, time.Hour)), s.sweep)
	s.life.Unlock()
	return nil
}

func (s *Store) Close() error {
	s.life.Lock()
	defer s.life.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
	}
	var err error
	if s.lock != nil && s.lock.Close() != nil {
		err = ErrIO
	}
	for _, d := range []*directory{s.state, s.receive, s.send, s.logs} {
		if d != nil && d.file.Close() != nil {
			err = ErrIO
		}
	}
	return err
}

func (s *Store) root(name string) *directory {
	switch name {
	case "logs":
		return s.logs
	case "receive":
		return s.receive
	case "send":
		return s.send
	}
	return nil
}

func digest(v any) string {
	b, _ := json.Marshal(v) // fixed, JSON-safe internal structs only
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func allowed(name string, log bool) bool {
	base, _, _ := strings.Cut(name, ".")
	// Windows versions disagree on device names with extensions. Reject
	// the trimmed base independently of the OS's treatment of the suffix.
	if len(name) == 0 || len(name) > 240 || strings.TrimSpace(name) != name || name[0] == '.' ||
		!filepath.IsLocal(strings.TrimRight(base, " ")) || !utf8.ValidString(name) || strings.Contains(strings.ToLower(name), ".v8-project.json") {
		return false
	}
	for _, r := range name {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" _-.(),+", r) {
			return false
		}
	}
	ext := strings.ToLower(filepath.Ext(name))
	if log {
		return ext == ".log"
	}
	switch ext {
	case ".epf", ".erf", ".cfe", ".cf", ".cfu", ".xml", ".zip", ".dt", ".mxl", ".csv", ".xlsx":
		return true
	}
	return false
}

func (r Request) valid() bool {
	if r.Offset < 0 || r.Limit < 0 {
		return false
	}
	switch r.Op {
	case "list":
		return (r.Root == "logs" || r.Root == "send" || r.Root == "receive") && r.Source == "" &&
			r.Target == "" && r.ID == "" && r.Limit <= MaxList && r.Offset <= maxDirectory
	case "read":
		return r.Root == "logs" && allowed(r.Source, true) && r.Target == "" && r.ID == "" && r.Limit <= MaxRead && r.Offset <= maxLog
	case "upload", "download":
		return r.Root == "" && r.ID != "" && len(r.ID) <= 128 && utf8.ValidString(r.ID) &&
			allowed(r.Source, false) && allowed(r.Target, false) && strings.EqualFold(filepath.Ext(r.Source), filepath.Ext(r.Target)) &&
			r.Offset == 0 && r.Limit == 0
	}
	return false
}

func (d *directory) names() ([]string, error) {
	if !d.valid() {
		return nil, ErrDenied
	}
	var h windows.Handle
	p := windows.CurrentProcess()
	err := windows.DuplicateHandle(p, windows.Handle(d.file.Fd()), p, &h, 0, false, windows.DUPLICATE_SAME_ACCESS)
	runtime.KeepAlive(d)
	if err != nil {
		return nil, ErrIO
	}
	f := os.NewFile(uintptr(h), "rdpdir")
	defer f.Close()
	names, err := f.Readdirnames(maxDirectory + 1)
	if err != nil && err != io.EOF {
		return nil, ErrIO
	}
	if len(names) > maxDirectory {
		return nil, ErrQuota
	}
	return names, nil
}

func (s *Store) list(ctx context.Context, r Request) (Result, error) {
	d := s.root(r.Root)
	s.listMu.Lock()
	names, err := d.names()
	s.listMu.Unlock()
	if err != nil {
		return Result{}, err
	}
	sort.Strings(names)
	limit := r.Limit
	if limit == 0 {
		limit = MaxList
	}
	var result Result
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if !allowed(name, r.Root == "logs") {
			continue
		}
		f, err := d.read(name)
		if err != nil {
			continue
		}
		i, err := info(f)
		f.Close()
		if err != nil || i.NumberOfLinks != 1 {
			continue
		}
		if result.Size >= r.Offset && len(result.Files) < limit {
			result.Files = append(result.Files, Entry{name, sizeOf(i)})
		}
		result.Size++
	}
	result.Offset = min(result.Size, r.Offset+int64(len(result.Files)))
	result.More = result.Offset < result.Size
	return result, nil
}

// Only put pre-sanitized application logs in Logs. Reject known credential
// markers and encoded blobs across the WHOLE log, including page boundaries.
var unsafeLog = regexp.MustCompile("(?i)password|passwd|парол|authorization|token|secret|api[_-]?key|/p|/n|\\.v8-project\\.json|[a-z0-9+/_=-]{64,}")

func (s *Store) readLog(r Request) (Result, error) {
	f, err := s.logs.read(r.Source)
	if err != nil {
		return Result{}, err
	}
	defer f.Close()
	i, err := info(f)
	if err != nil || sizeOf(i) > maxLog {
		return Result{}, ErrDenied
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLog+1))
	if err != nil || int64(len(data)) != sizeOf(i) || i.NumberOfLinks != 1 || !utf8.Valid(data) ||
		bytes.IndexByte(data, 0) >= 0 || unsafeLog.Match(data) {
		return Result{}, ErrDenied
	}
	start := int(r.Offset)
	if start > len(data) || (start < len(data) && !utf8.RuneStart(data[start])) {
		return Result{}, ErrProtocol
	}
	limit := r.Limit
	if limit == 0 {
		limit = MaxRead
	}
	end := min(len(data), start+limit)
	for end > start && end < len(data) && !utf8.RuneStart(data[end]) {
		end--
	}
	if end == start && start < len(data) {
		return Result{}, ErrProtocol
	}
	return Result{Size: int64(len(data)), Offset: int64(end), Text: string(data[start:end]), More: end < len(data)}, nil
}
