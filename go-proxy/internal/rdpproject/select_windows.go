// Package rdpproject is the read-only adapter for Harness db-list.
// Only the PC ever opens a project. No path, argv or password is accepted
// from a tool call. All outward errors are deliberately coarse.
package rdpproject

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/v8select"
)

var (
	ErrChoose      = v8select.ErrDatabase
	ErrUnavailable = errors.New("project_unavailable")
	ErrPlatform    = v8select.ErrPlatform
	ErrAuth        = errors.New("authentication_unavailable")
	ErrMismatch    = errors.New("target_mismatch")
	ErrRoute       = errors.New("choose_channel")
)

type Record struct {
	ID, Name, Type, User, Password, Path, Server, Ref, V8Path, Environment string
	Aliases, Branches                                                      []string
	SecureCommandLine                                                      *bool
	Toolkit                                                                struct {
		Mode, Terminal, Channel string
		Port                    int
	}
}

func (Record) String() string   { return "[project record]" }
func (Record) GoString() string { return "[project record]" }

type Registry struct {
	Databases         []Record
	Default, V8Path   string
	SecureCommandLine bool
	version, dir      string
	stamp             [32]byte
}

// Compare the exact local snapshot chosen by the owner, even if the size and
// timestamp were preserved. The stamp never enters a launch or the ledger.
func (r Registry) Snapshot() [32]byte { return r.stamp }
func (Registry) String() string       { return "[local registry]" }
func (Registry) GoString() string     { return "[local registry]" }

type Selection struct {
	Database, Branch, Terminal, Registration, Version, Client, Mode, Channel string
	Ensure, Local                                                            bool
	// Explicit decisions by the local owner. Never populated from MCP.
	Windows     bool
	SecretNames []string
}

func readLocal(dir, name string, limit int64) ([]byte, string, error) {
	if !filepath.IsAbs(dir) || len(filepath.VolumeName(dir)) != 2 || filepath.Clean(dir) != dir {
		return nil, "", ErrUnavailable
	}
	for p := dir; filepath.Dir(p) != p; p = filepath.Dir(p) {
		info, e := os.Lstat(p)
		if e != nil || !info.IsDir() || reparse(info) {
			return nil, "", ErrUnavailable
		}
	}
	file := filepath.Join(dir, name)
	info, e := os.Lstat(file)
	if e != nil || !info.Mode().IsRegular() || reparse(info) || info.Size() > limit {
		return nil, "", ErrUnavailable
	}
	f, e := os.Open(file)
	if e != nil {
		return nil, "", ErrUnavailable
	}
	defer f.Close()
	opened, e := f.Stat()
	if e != nil || !os.SameFile(info, opened) {
		return nil, "", ErrUnavailable
	}
	data, e := io.ReadAll(io.LimitReader(f, limit+1))
	end, statErr := os.Lstat(file)
	if e != nil || statErr != nil || int64(len(data)) != info.Size() || !os.SameFile(info, end) || !info.ModTime().Equal(end.ModTime()) {
		return nil, "", ErrUnavailable
	}
	return bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano()), nil
}
func reparse(info os.FileInfo) bool {
	d, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return !ok || d.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
func Read(dir string) (Registry, error) {
	var r Registry
	b, v, e := readLocal(dir, ".v8-project.json", 1<<20)
	defer clear(b)
	if e != nil || json.Unmarshal(b, &r) != nil || len(r.Databases) == 0 {
		return Registry{}, ErrUnavailable
	}
	if !v8select.Valid(r.entries()) {
		return Registry{}, ErrChoose
	}
	r.version, r.dir = v, dir
	r.stamp = sha256.Sum256(b)
	return r, nil
}
func Branch(dir string) string {
	data, _, e := readLocal(filepath.Join(dir, ".git"), "HEAD", 4096)
	if e != nil {
		return ""
	}
	b, _ := strings.CutPrefix(strings.TrimSpace(string(data)), "ref: refs/heads/")
	if b == strings.TrimSpace(string(data)) {
		return ""
	}
	return b
}
func (r Registry) entries() []v8select.Entry {
	entries := make([]v8select.Entry, len(r.Databases))
	for i, d := range r.Databases {
		entries[i] = v8select.Entry{ID: d.ID, Name: d.Name, Aliases: d.Aliases, Branches: d.Branches, V8Path: d.V8Path}
	}
	return entries
}

func (r Registry) Select(explicit, branch string) (Record, error) {
	i, e := v8select.Database(r.entries(), explicit, branch, r.Default)
	if e != nil {
		return Record{}, e
	}
	return r.Databases[i], nil
}

func (r Registry) target(d Record, local bool) string {
	file := d.Path
	if local && d.Type == "file" && file != "" && r.dir != "" && filepath.IsLocal(file) {
		file = filepath.Join(r.dir, file)
	}
	return rdplaunch.Target(d.Type, file, d.Server, d.Ref)
}

func first(items ...string) string {
	for _, v := range items {
		if v != "" {
			return v
		}
	}
	return ""
}

// Resolve creates a fresh launch, scoped to a verified registration and a
// trusted platform on the execution host. The version is non-secret metadata.
func (r Registry) Resolve(s Selection, c rdplaunch.Catalog) (rdplaunch.Request, string, error) {
	var zero rdplaunch.Request
	var db Record
	var e error
	if len(r.Databases) > 0 {
		db, e = r.Select(s.Database, s.Branch)
		if e != nil {
			return zero, "", e
		}
		secure := r.SecureCommandLine
		if db.SecureCommandLine != nil {
			secure = *db.SecureCommandLine
		}
		if secure {
			return zero, "", ErrAuth
		}
		if strings.EqualFold(strings.TrimSpace(db.Environment), "production") || db.Toolkit.Terminal != "" && db.Toolkit.Terminal != s.Terminal {
			return zero, "", ErrMismatch
		}
		switch t := db.Toolkit; t.Mode {
		case "":
			if t.Terminal != "" || t.Port != 0 || t.Channel != "" {
				return zero, "", ErrRoute
			}
		case "dvc":
			if t.Channel == "" || t.Port != 0 {
				return zero, "", ErrRoute
			}
			if s.Local {
				return zero, "", ErrMismatch
			}
		case "embedded":
			if t.Port < 1 || t.Port > 65535 || t.Channel != "" || t.Terminal != "" {
				return zero, "", ErrRoute
			}
		default:
			return zero, "", ErrRoute
		}
		if !s.Local && db.Toolkit.Mode != "" && db.Toolkit.Mode != "dvc" {
			return zero, "", ErrMismatch
		}
	} else if s.Registration == "" || s.Database != "" {
		return zero, "", ErrChoose
	}
	target := r.target(db, s.Local)
	if db.ID != "" && target == "" {
		return zero, "", ErrMismatch
	}
	// A registration identifies an address, not the account selected by the owner.
	if s.Registration != "" && s.Database == "" && db.ID != "" {
		for _, other := range r.Databases {
			if other.ID != db.ID && r.target(other, s.Local) == target {
				return zero, "", ErrChoose
			}
		}
	}
	var reg rdplaunch.Database
	for _, b := range c.Databases {
		if s.Registration != "" && b.ID != s.Registration || target != "" && b.Target != target {
			continue
		}
		if reg.ID != "" {
			return zero, "", ErrChoose
		}
		reg = b
	}
	if reg.ID == "" || reg.Target == "" {
		return zero, "", ErrMismatch
	}
	platforms := make([]v8select.Platform, len(c.Platforms))
	for i, p := range c.Platforms {
		platforms[i] = v8select.Platform{Client: p.Client, Version: p.Version}
	}
	i, e := v8select.Choose(platforms, first(s.Client, "1cv8"), s.Version, db.V8Path, r.V8Path)
	if e != nil {
		return zero, "", e
	}
	p := c.Platforms[i]
	q := rdplaunch.Request{ID: reg.ID, Target: reg.Target, Version: p.Version, Client: p.Client, Image: p.Image, Mode: first(s.Mode, "enterprise"), Auth: "interactive"}
	if q.Mode != "enterprise" && q.Mode != "designer" || q.Mode == "designer" && (s.Ensure || q.Client != "1cv8") {
		return zero, "", ErrPlatform
	}
	if s.Ensure {
		if s.Local {
			if db.Toolkit.Mode != "embedded" || db.Toolkit.Port < 1 || db.Toolkit.Port > 65535 {
				return zero, "", ErrRoute
			}
			q.Toolkit = "embedded"
			q.Port = db.Toolkit.Port
		} else {
			if db.Toolkit.Mode != "" && db.Toolkit.Mode != "dvc" || s.Channel != "" && db.Toolkit.Channel != "" && s.Channel != db.Toolkit.Channel {
				return zero, "", ErrRoute
			}
			q.Toolkit = "dvc"
			q.Channel = first(s.Channel, db.Toolkit.Channel)
			if q.Channel == "" {
				return zero, "", ErrRoute
			}
		}
	}
	if s.Windows {
		if db.User != "" || db.Password != "" {
			return zero, "", ErrAuth
		}
		q.Auth = "windows"
	} else if db.User != "" {
		q.User = db.User
		q.Auth = "password"
		q.Password = db.Password
		if strings.HasPrefix(strings.ToLower(db.Password), "secret://") {
			key, ok := strings.CutPrefix(db.Password, "secret://env/")
			if !ok || key == "" || !slices.Contains(s.SecretNames, key) {
				return zero, "", ErrAuth
			}
			value, ok := os.LookupEnv(key)
			if !ok || value == "" || strings.HasPrefix(strings.ToLower(value), "secret://") {
				return zero, "", ErrAuth
			}
			q.Password = value
		}
	} else if db.Password != "" {
		return zero, "", ErrAuth
	}
	version := rdpops.Hash(r.version, db.ID, q.User, q.Auth, q.Target, q.ID, q.Version, q.Client, q.Mode, q.Toolkit, q.Channel)
	if q.Image != "" {
		version = rdpops.Hash(version, q.Image)
	}
	return q, version, nil
}
