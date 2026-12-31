// Package rdplaunch launches a selected registration on a verified platform.
// The caller owns authorization, pairing and deduplication.
package rdplaunch

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/windows"
)

var (
	ErrDenied   = errors.New("launch_denied")
	ErrRegistry = errors.New("launch_registry_unavailable")
	ErrTarget   = errors.New("launch_target_unavailable")
	ErrPlatform = errors.New("launch_platform_unavailable")
	ErrToolkit  = errors.New("launch_toolkit_unavailable")
	ErrStart    = errors.New("launch_failed")
)

// Config belongs to the terminal owner. Never accept it from a launch request.
type Config struct {
	// Installed is enabled only by a mutually confirmed terminal policy.
	// It is never accepted from the wire or a local launch declaration.
	Installed bool `json:"-"`
	// Guard is a live local authorization check, never part of policy JSON.
	Guard     func() bool        `json:"-"`
	Debug     *DebugRegistration `json:"debug,omitempty"`
	TestOnly  bool               `json:"test_only"`
	Targets   []string           `json:"targets"`
	Platforms []Artifact         `json:"platforms"`
	Toolkit   Artifact           `json:"toolkit"`
}

type Artifact struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type Catalog struct {
	Databases []Database `json:"databases"`
	Platforms []Platform `json:"platforms"`
}

type Database struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Target   string `json:"target"`
	Location string `json:"location,omitempty"`
}

type Platform struct {
	Version string `json:"version"`
	Client  string `json:"client"`
	Image   string `json:"image,omitempty"`
}

type registration struct {
	Database
	path, server, ref string
}

// Match the v2 address component from КомпонентыАдресаБазы in the S18 EPF.
// No address, host or login is sent in clear text. A mapped drive cannot be
// compared as a local disk. An unknown location never authorizes a probe.
func (r registration) location() string {
	var fields []any
	if r.path != "" {
		root, err := windows.UTF16PtrFromString(filepath.VolumeName(r.path) + "\\")
		host, hostErr := os.Hostname()
		if err != nil || hostErr != nil || host == "" || windows.GetDriveType(root) != windows.DRIVE_FIXED {
			return ""
		}
		fields = []any{"v1", "local", strings.ToLower(host), strings.ToLower(r.path)}
	} else if r.server != "" && r.ref != "" {
		server, raw, explicit := strings.Cut(r.server, ":")
		port := 1541
		if explicit {
			var err error
			if port, err = strconv.Atoi(raw); err != nil || port < 1 || port > 65535 {
				return ""
			}
		}
		fields = []any{"v1", "server", strings.ToLower(server), port, strings.ToLower(r.ref)}
	} else {
		return ""
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

var (
	validName     = regexp.MustCompile(`^[\pL\pN_ .,()\-]{1,120}$`)
	validID       = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	validServer   = regexp.MustCompile(`^[\pL\pN_][\pL\pN_.\-]{0,252}(:[0-9]{1,5})?$`)
	validRef      = regexp.MustCompile(`^[\pL\pN_][\pL\pN_. \-]{0,127}$`)
	fileConnect   = regexp.MustCompile(`(?i)^File="([^"]+)";?$`)
	serverConnect = regexp.MustCompile(`(?i)^Srvr="([^"]+)";Ref="([^"]+)";?$`)
)

// Target fingerprints only a connection address, never credentials. Empty
// means invalid, not a wildcard. A fingerprint is not proof of authorization.
func Target(kind, path, server, ref string) string {
	var value string
	switch kind {
	case "file":
		if server != "" || ref != "" {
			return ""
		}
		path = normalizePath(path)
		if path == "" {
			return ""
		}
		value = "file\x00" + strings.ToLower(path)
	case "server":
		if path != "" || !validServer.MatchString(server) || !validRef.MatchString(ref) || strings.TrimSpace(ref) != ref {
			return ""
		}
		if _, s, ok := strings.Cut(server, ":"); ok {
			if port, e := strconv.Atoi(s); e != nil || port == 0 || port > 65535 {
				return ""
			}
		}
		value = "server\x00" + strings.ToLower(server) + "\x00" + ref
	default:
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// Never pass through paired or arbitrary Connect parameters, including login
// data. Only the two supported shapes are rebuilt as /F or /S at launch.
func registrations(data []byte) ([]registration, error) {
	if !utf8.Valid(data) {
		return nil, ErrRegistry
	}
	var entries []registration
	var name, id, connect string
	var invalid bool
	seen := map[string]bool{}
	finish := func() {
		if invalid || !validID.MatchString(id) || id == "00000000-0000-0000-0000-000000000000" || !validName.MatchString(name) {
			return
		}
		r := registration{Database: Database{ID: id, Name: name}}
		if m := fileConnect.FindStringSubmatch(connect); m != nil {
			r.path = normalizePath(m[1])
			r.Target = Target("file", r.path, "", "")
		} else if m := serverConnect.FindStringSubmatch(connect); m != nil {
			r.server, r.ref = m[1], m[2]
			r.Target = Target("server", "", r.server, r.ref)
		}
		if r.Target != "" {
			entries = append(entries, r)
		}
	}
	for raw := range strings.SplitSeq(strings.TrimPrefix(string(data), "\ufeff"), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "[") {
			finish()
			name, id, connect, invalid = "", "", "", false
			if strings.HasSuffix(line, "]") {
				name = line[1 : len(line)-1]
			}
			continue
		}
		key, v, ok := strings.Cut(line, "=")
		if !ok || name == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "id":
			v = strings.ToLower(strings.TrimSpace(v))
			if seen[v] && validID.MatchString(v) {
				return nil, ErrRegistry
			}
			seen[v] = true
			invalid = invalid || id != ""
			id = v
		case "connect":
			invalid = invalid || connect != ""
			connect = strings.TrimSpace(v)
		}
	}
	finish()
	return entries, nil
}

func currentRegistrations() ([]registration, error) {
	root, err := windows.KnownFolderPath(windows.FOLDERID_RoamingAppData, 0)
	if err != nil {
		return nil, ErrRegistry
	}
	path := filepath.Join(root, "1C", "1CEStart", "ibases.v8i")
	if _, e := os.Lstat(path); errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	var files heldFiles
	defer files.close()
	file, err := files.open(path, false)
	if err != nil {
		return nil, ErrRegistry
	}
	const limit = 4 << 20
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(data) > limit {
		return nil, ErrRegistry
	}
	defer clear(data)
	return registrations(data)
}

// LocalTargets exposes only names and identifiers to the local setup CLI.
func LocalTargets() ([]Database, error) {
	entries, err := currentRegistrations()
	if err != nil {
		return nil, err
	}
	out := make([]Database, 0, len(entries))
	for _, r := range entries {
		out = append(out, r.Database)
	}
	return out, nil
}

func Discover(cfg Config) (Catalog, error) {
	return discover(cfg, currentRegistrations, installedPlatforms)
}

func discover(cfg Config, registrations func() ([]registration, error), installed func() ([]installation, error)) (Catalog, error) {
	if !cfg.TestOnly && !cfg.Installed {
		return Catalog{}, ErrDenied
	}
	entries, err := registrations()
	if err != nil {
		return Catalog{}, err
	}
	out := Catalog{Databases: []Database{}, Platforms: []Platform{}}
	for _, e := range entries {
		if cfg.Installed || slices.Contains(cfg.Targets, e.Target) {
			if cfg.Installed {
				e.Location = e.location()
			}
			out.Databases = append(out.Databases, e.Database)
		}
	}
	if cfg.Installed {
		images, err := installed()
		if err != nil {
			return Catalog{}, err
		}
		set := installationSet(images)
		for i, db := range out.Databases {
			out.Databases[i].ID = installedID(db, set)
		}
		for _, image := range images {
			out.Platforms = append(out.Platforms, image.Platform)
		}
		return out, nil
	}
	seen := map[Platform]bool{}
	for _, a := range cfg.Platforms {
		var files heldFiles
		p, err := files.platform(a, platformVersion)
		files.close()
		if err != nil {
			continue
		}
		if seen[p] {
			return Catalog{}, ErrPlatform
		}
		seen[p] = true
		out.Platforms = append(out.Platforms, p)
	}
	return out, nil
}
