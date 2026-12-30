package rdplaunch

import (
	"context"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Request is a single launch over an authenticated connection. Do not copy
// this structure into the MCP schema, a result, diagnostic or operation log.
type Request struct {
	Debug    bool   `json:"dbgs,omitempty"`
	ID       string `json:"id"`
	Target   string `json:"target"`
	Version  string `json:"version"`
	Client   string `json:"client"`
	Mode     string `json:"mode"`
	Auth     string `json:"auth"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	Toolkit  string `json:"toolkit,omitempty"`
	Channel  string `json:"channel,omitempty"`
	Port     int    `json:"port,omitempty"`
}

func (Request) String() string   { return "[1C launch]" }
func (Request) GoString() string { return "[1C launch]" }

var validChannel = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func safeLoginPart(s string) bool {
	return len(s) <= 1024 && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0 &&
		!strings.Contains(s, `"`) && !strings.HasPrefix(strings.TrimSpace(s), "/") &&
		!strings.HasPrefix(strings.ToLower(strings.TrimSpace(s)), "secret://")
}

// Rebuild every switch. There is deliberately no field for an executable,
// an arbitrary switch, a /C value, or even the address of a database.
func arguments(r Request, db registration, epf string) ([]string, error) {
	var mode string
	switch r.Mode {
	case "enterprise":
		mode = "ENTERPRISE"
	case "designer":
		if r.Client != "1cv8" || r.Toolkit != "" {
			return nil, ErrDenied
		}
		mode = "DESIGNER"
	default:
		return nil, ErrDenied
	}
	args := []string{mode}
	if db.path != "" {
		args = append(args, "/F", db.path)
	} else {
		args = append(args, "/S", db.server+`\`+db.ref)
	}
	auth := ""
	switch r.Auth {
	case "windows", "interactive":
		if r.User != "" || r.Password != "" {
			return nil, ErrDenied
		}
		if r.Auth == "windows" {
			args = append(args, "/WA")
			auth = ";auth=windows"
		}
	case "password":
		if strings.TrimSpace(r.User) == "" || !safeLoginPart(r.User) || !safeLoginPart(r.Password) {
			return nil, ErrDenied
		}
		args = append(args, "/N", r.User)
		if r.Password != "" {
			args = append(args, "/P", r.Password)
		}
		auth = ";auth=password;pwd=" + url.QueryEscape(r.Password)
	default:
		return nil, ErrDenied
	}
	var startup string
	switch r.Toolkit {
	case "":
		if r.Port != 0 || r.Channel != "" {
			return nil, ErrDenied
		}
		return args, nil
	case "dvc":
		if !validChannel.MatchString(r.Channel) || r.Port != 0 {
			return nil, ErrDenied
		}
		startup = "startup;mode=dvc;channel=" + r.Channel
	case "embedded":
		if r.Port < 1 || r.Port > 65535 || r.Channel != "" {
			return nil, ErrDenied
		}
		startup = "startup;mode=embedded;port=" + strconv.Itoa(r.Port)
	default:
		return nil, ErrDenied
	}
	return append(args, "/Execute", epf, "/C", startup+auth), nil
}

type launcher struct {
	registrations func() ([]registration, error)
	version       func(string) string
	spawn         func(string, []string) (*Process, error)
}

// Start revalidates the selected registration and files immediately before
// creation. Cancellation never terminates an already created process.
func Start(ctx context.Context, cfg Config, r Request) (*Process, error) {
	return (launcher{currentRegistrations, platformVersion, spawn}).start(ctx, cfg, r)
}

func (l launcher) start(ctx context.Context, cfg Config, r Request) (*Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !cfg.TestOnly || r.ID == "" || r.Target == "" || !slices.Contains(cfg.Targets, r.Target) {
		return nil, ErrDenied
	}
	var files heldFiles
	defer files.close()
	var exe string
	for _, a := range cfg.Platforms {
		var candidate heldFiles
		p, e := candidate.platform(a, l.version)
		if e != nil || p.Client != r.Client || p.Version != r.Version {
			candidate.close()
			continue
		}
		if exe != "" {
			candidate.close()
			return nil, ErrPlatform
		}
		exe = a.Path
		files = candidate
	}
	if exe == "" {
		return nil, ErrPlatform
	}
	if r.Toolkit != "" && (!strings.EqualFold(filepath.Ext(cfg.Toolkit.Path), ".epf") || !files.verify(cfg.Toolkit)) {
		return nil, ErrToolkit
	}

	entries, err := l.registrations()
	if err != nil {
		return nil, ErrRegistry
	}
	var db registration
	for _, e := range entries {
		if e.ID == r.ID && e.Target == r.Target {
			if db.ID != "" {
				return nil, ErrTarget
			}
			db = e
		}
	}
	if db.ID == "" {
		return nil, ErrTarget
	}
	if db.path != "" {
		if _, err := files.open(filepath.Join(db.path, "1Cv8.1CD"), true); err != nil {
			return nil, ErrTarget
		}
	}
	args, err := arguments(r, db, cfg.Toolkit.Path)
	if err != nil {
		return nil, err
	}
	defer func() { clear(args) }()
	var debug *debugSession
	if r.Debug {
		d := cfg.Debug
		if d == nil || r.Toolkit == "" || r.Mode != "enterprise" || r.Auth != "password" ||
			r.Version != d.Version || r.Client != d.Client || d.Port < 1024 || int(d.Port) == r.Port ||
			cfg.Guard == nil || !cfg.Guard() || ctx.Err() != nil || cfg.DebugPreflight() != "absent" {
			return nil, ErrDenied
		}
		var chosen Artifact
		for _, image := range cfg.Platforms {
			if image.Path == exe {
				chosen = image
			}
		}
		if files.debugPair(chosen, d.Server, r.Version) != nil || !cfg.Guard() {
			return nil, ErrPlatform
		}
		debug, err = openConsole(debugImages{chosen, *d})
		if err != nil {
			return nil, err
		}
		defer func() {
			if debug != nil {
				debug.close()
			}
		}()
		if !debug.ready(ctx) {
			return nil, ErrStart
		}
		debug.expected = expectedDebugClient(r.Client, r.User, db.ref)
		port := strconv.Itoa(int(d.Port))
		args[len(args)-1] += ";debug_dbgs_port=" + port
		args = append(args, "/DEBUG", "-http", "-attach", "/DEBUGGERURL", "http://127.0.0.1:"+port)
	}
	if cfg.Guard != nil && !cfg.Guard() {
		return nil, ErrDenied
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if debug != nil && debug.server.listener(debug.port) != listenerOwned {
		return nil, ErrStart
	}
	proc, err := l.spawn(exe, args)
	if err != nil {
		return nil, ErrStart
	}
	// 1C may not have opened the EPF when CreateProcess returns.
	proc.files = files
	proc.debug, debug = debug, nil
	files = nil
	return proc, nil
}
