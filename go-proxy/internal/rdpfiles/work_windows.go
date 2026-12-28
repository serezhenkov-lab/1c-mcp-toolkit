package rdpfiles

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

// Development-only workspace. The caller chooses a bounded set of test
// artifacts, not a DOS path, executable, glob or arbitrary download source.
const (
	maxWorkBytes = 8 << 20
	maxWorkFiles = 64
	maxWorkDepth = 6
)

type Selection struct {
	Name string `json:"name"`
	SHA  string `json:"sha256"`
}
type Found struct {
	Selection
	Size int64 `json:"size"`
}
type Search struct {
	Folder   string `json:"folder,omitempty"`
	Contains string `json:"contains,omitempty"`
}
type Matches struct {
	Files    []Found `json:"files"`
	Complete bool    `json:"complete"`
}
type Preparation struct {
	ID     string      `json:"id"`
	Files  []Selection `json:"files"`
	Target string      `json:"target"`
}
type Prepared struct {
	Size      int64  `json:"size"`
	SHA       string `json:"sha256,omitempty"`
	Count     int    `json:"files"`
	Published bool   `json:"published"`
	Moved     bool   `json:"moved"`
	Reason    string `json:"reason,omitempty"`
}

func WorkMethod(m string) bool {
	switch m {
	case "copy_file", "move_file", "archive_files":
		return true
	}
	return false
}
func (p Prepared) Valid(method string) bool {
	if !WorkMethod(method) || p.Size < 0 || p.Size > maxWorkBytes || p.Count < 0 || p.Count > maxWorkFiles {
		return false
	}
	if !p.Published {
		if p.Count != 0 || p.Moved || p.SHA != "" || p.Size != 0 {
			return false
		}
		switch p.Reason {
		case "file_denied", "file_quota", "file_changed", "file_exists", "file_io", "file_space", "file_interrupted", "file_unavailable", "file_integrity":
			return true
		}
		return false
	}
	if !validHash(p.SHA) || p.Count == 0 || method != "archive_files" && p.Count != 1 {
		return false
	}
	if method == "move_file" {
		return p.Moved && p.Reason == "" || !p.Moved && p.Reason == "copy_only"
	}
	return !p.Moved && p.Reason == ""
}
func workLeaf(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".xml", ".csv", ".zip":
		return allowed(name, false)
	}
	return false
}
func component(part string) bool {
	return part != "" && len(part) <= 96 && strings.TrimRight(part, " .") == part && allowed(part+".xml", false)
}
func workFolder(folder string) bool {
	if folder == "" {
		return true
	}
	parts := strings.Split(folder, "/")
	if len(parts) > maxWorkDepth || len(folder) > 220 {
		return false
	}
	for _, part := range parts {
		if !component(part) {
			return false
		}
	}
	return true
}
func splitSource(name string) (string, string, bool) {
	i := strings.LastIndexByte(name, '/')
	folder, leaf := "", name
	if i >= 0 {
		folder, leaf = name[:i], name[i+1:]
	}
	return folder, leaf, i != 0 && len(name) <= 240 && workFolder(folder) && workLeaf(leaf)
}
func (q Search) Valid() bool {
	return workFolder(q.Folder) && len(q.Contains) <= 72 && !strings.ContainsAny(q.Contains, "/\\:\x00")
}
func (p Preparation) Fingerprint() string { return digest(p) }
func (p Preparation) Valid(m string) bool {
	id, e := uuid.Parse(p.ID)
	if e != nil || id.Version() != 7 || id.String() != p.ID || !WorkMethod(m) || !workLeaf(p.Target) || len(p.Files) == 0 || len(p.Files) > maxWorkFiles {
		return false
	}
	if m == "archive_files" {
		if !strings.EqualFold(filepath.Ext(p.Target), ".zip") {
			return false
		}
	} else if len(p.Files) != 1 || !strings.EqualFold(filepath.Ext(p.Target), filepath.Ext(p.Files[0].Name)) {
		return false
	}
	seen := map[string]bool{}
	for _, v := range p.Files {
		_, _, ok := splitSource(v.Name)
		key := strings.ToLower(v.Name)
		if !ok || seen[key] || !validHash(v.SHA) {
			return false
		}
		seen[key] = true
	}
	return true
}
func (d *directory) subdir(part string) (*directory, error) {
	if !component(part) || !d.valid() {
		return nil, ErrDenied
	}
	f, e := openAt(d.file, part, true, readAccess, dirShare, windows.FILE_OPEN, nil)
	if e != nil {
		return nil, ErrDenied
	}
	child := &directory{file: f, path: filepath.Join(d.path, part)}
	if !child.valid() {
		f.Close()
		return nil, ErrDenied
	}
	return child, nil
}

// Keep all ancestors pinned through the last check on the selected handle.
func descend(d *directory, folder string, visit func(*directory) error) error {
	if !d.valid() || !workFolder(folder) {
		return ErrDenied
	}
	if folder == "" {
		return visit(d)
	}
	part, rest, _ := strings.Cut(folder, "/")
	child, e := d.subdir(part)
	if e != nil {
		return e
	}
	defer child.file.Close()
	return descend(child, rest, visit)
}
func (s *Store) Find(ctx context.Context, q Search) (Matches, error) {
	s.life.RLock()
	defer s.life.RUnlock()
	if s.closed || s.receive == nil || !q.Valid() {
		return Matches{}, ErrDenied
	}
	s.listMu.Lock()
	defer s.listMu.Unlock()
	out := Matches{Files: []Found{}, Complete: true}
	left, remaining := 256, min(s.cfg.MaxFileBytes, int64(maxWorkBytes))
	query := strings.ToLower(q.Contains)
	var scan func(*directory, string) error
	scan = func(d *directory, prefix string) error {
		if permitted(ctx) != nil {
			return ErrInterrupted
		}
		names, e := d.names()
		if e != nil {
			return e
		}
		sort.Strings(names)
		for _, name := range names {
			if name == ".rdpfiles-v1" || strings.HasPrefix(name, ".") {
				continue
			}
			if left == 0 || len(out.Files) >= maxWorkFiles {
				out.Complete = false
				return nil
			}
			left--
			if permitted(ctx) != nil {
				return ErrInterrupted
			}
			full := name
			if prefix != "" {
				full = prefix + "/" + name
			}
			if sub, e := d.subdir(name); e == nil {
				if workFolder(full) {
					e = scan(sub, full)
				} else {
					out.Complete = false
				}
				sub.file.Close()
				if e != nil {
					return e
				}
				continue
			}
			if !workLeaf(name) || len(full) > 240 {
				out.Complete = false
				continue
			}
			if !strings.Contains(strings.ToLower(name), query) {
				continue
			}
			f, e := d.read(name)
			if e != nil {
				out.Complete = false
				continue
			}
			n, e := f.Stat()
			if e != nil || n.Size() > remaining {
				f.Close()
				out.Complete = false
				continue
			}
			h, e := hashFile(ctx, f, n.Size())
			f.Close()
			if e != nil {
				return ErrIO
			}
			remaining -= n.Size()
			out.Files = append(out.Files, Found{Selection{full, h}, n.Size()})
		}
		return nil
	}
	err := descend(s.receive, q.Folder, func(d *directory) error { return scan(d, q.Folder) })
	if err != nil || permitted(ctx) != nil {
		return Matches{}, ErrDenied
	}
	return out, nil
}
func (out Matches) Valid() bool {
	if len(out.Files) > maxWorkFiles {
		return false
	}
	remaining := int64(maxWorkBytes)
	for _, row := range out.Files {
		_, _, ok := splitSource(row.Name)
		if !ok || !validHash(row.SHA) || row.Size < 0 || row.Size > remaining {
			return false
		}
		remaining -= row.Size
	}
	return true
}
func readSelected(d *directory, file Selection, limit int64, move bool, consume func(*os.File, []byte) error) error {
	folder, name, ok := splitSource(file.Name)
	if !ok {
		return ErrDenied
	}
	return descend(d, folder, func(dir *directory) error {
		access := uint32(readAccess)
		if move {
			access |= windows.DELETE
		}
		f, e := dir.open(name, access, windows.FILE_SHARE_READ, windows.FILE_OPEN)
		if e != nil {
			return e
		}
		defer f.Close()
		b, e := io.ReadAll(io.LimitReader(f, limit+1))
		if e != nil {
			return ErrIO
		}
		if int64(len(b)) > limit {
			return ErrQuota
		}
		if checksum(b) != file.SHA {
			return ErrChanged
		}
		return consume(f, b)
	})
}
func (s *Store) Prepare(ctx context.Context, m string, p Preparation) (Prepared, error) {
	s.life.RLock()
	defer s.life.RUnlock()
	if s.closed || s.receive == nil || s.send == nil || !p.Valid(m) {
		return Prepared{}, ErrDenied
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if permitted(ctx) != nil {
		return Prepared{}, ErrInterrupted
	}
	budget := min(s.cfg.MaxTempBytes, int64(maxWorkBytes))
	available := s.cfg.MaxTempBytes
	for _, rec := range s.records {
		if rec.state == 0 {
			available -= rec.Source.Size
		}
	}
	budget = min(budget, available, s.cfg.MaxFileBytes)
	if budget < 0 {
		return Prepared{}, ErrQuota
	}
	if m != "archive_files" {
		var result Prepared
		e := readSelected(s.receive, p.Files[0], budget, m == "move_file", func(src *os.File, data []byte) error {
			var err error
			result, err = s.publishWork(ctx, p, data, src, m == "move_file")
			return err
		})
		return result, e
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	remaining := budget
	for _, file := range p.Files {
		if permitted(ctx) != nil {
			return Prepared{}, ErrInterrupted
		}
		e := readSelected(s.receive, file, remaining, false, func(_ *os.File, data []byte) error {
			remaining -= int64(len(data))
			w, e := z.CreateHeader(&zip.FileHeader{Name: file.Name, Method: zip.Store})
			if e != nil {
				return ErrIO
			}
			if _, e = w.Write(data); e != nil {
				return ErrIO
			}
			return nil
		})
		if e != nil {
			return Prepared{}, e
		}
	}
	if z.Close() != nil {
		return Prepared{}, ErrIO
	}
	if int64(b.Len()) > budget {
		return Prepared{}, ErrQuota
	}
	return s.publishWork(ctx, p, b.Bytes(), nil, false)
}
func (s *Store) publishWork(ctx context.Context, p Preparation, data []byte, source *os.File, move bool) (Prepared, error) {
	size := int64(len(data))
	free, e := s.send.freeBytes()
	if e != nil || free < uint64(s.cfg.ReserveBytes)+uint64(size) {
		return Prepared{}, ErrSpace
	}
	if permitted(ctx) != nil {
		return Prepared{}, ErrInterrupted
	}
	draft, e := s.send.open(".work-"+p.ID+".tmp", editAccess, 0, windows.FILE_CREATE)
	if e != nil {
		return Prepared{}, e
	}
	var out Prepared
	defer func() {
		if !out.Published {
			removeByHandle(draft)
		}
		draft.Close()
	}()
	if n, e := draft.Write(data); e != nil || n != len(data) || draft.Sync() != nil {
		return Prepared{}, ErrIO
	}
	h, e := hashFile(ctx, draft, size)
	if e != nil || h != checksum(data) {
		return Prepared{}, ErrIntegrity
	}
	if permitted(ctx) != nil {
		return Prepared{}, ErrInterrupted
	}
	if e = s.send.publish(draft, p.Target); e != nil {
		return Prepared{}, e
	}
	out = Prepared{Published: true, Size: size, SHA: h, Count: len(p.Files)}
	if move {
		// Both source and published target are still bound to the verified file
		// handles. A lost grant after publication leaves two verified copies.
		out.Reason = "copy_only"
		i, e := info(source)
		if e == nil && i.NumberOfLinks == 1 && strings.EqualFold(realPath(draft), filepath.Join(s.send.path, p.Target)) && permitted(ctx) == nil && removeByHandle(source) == nil {
			out.Moved = true
			out.Reason = ""
		}
	}
	return out, nil
}
