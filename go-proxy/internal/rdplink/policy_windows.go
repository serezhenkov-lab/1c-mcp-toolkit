package rdplink

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdpfiles"
)

type Roots struct {
	Send      string `json:"send,omitempty"`
	Receive   string `json:"receive,omitempty"`
	Logs      string `json:"logs,omitempty"`
	FileBytes int64  `json:"max_file_bytes,omitempty"`
	TempBytes int64  `json:"max_temp_bytes,omitempty"`
}

func (r Roots) Open(protected ...string) (*rdpfiles.Store, error) {
	exe, e := os.Executable()
	if e != nil {
		return nil, e
	}
	protected = append(protected, exe)
	for _, pc := range []bool{false, true} {
		path, e := ProfileDir(pc)
		if e != nil {
			return nil, e
		}
		protected = append(protected, path)
	}
	return rdpfiles.Open(rdpfiles.Config{Send: r.Send, Receive: r.Receive, Logs: r.Logs, Protected: protected, MaxFileBytes: r.FileBytes, MaxTempBytes: r.TempBytes})
}

var Permissions = []string{"list", "read", "upload", "download", "list_1c", "start_1c", "ensure_toolkit", "run_task", "list_processes", "stop_process", "list_tasks", "run_report", "check_dbgs", "debug_toolkit", "workspace_status", "find_files", "copy_file", "move_file", "archive_files", "open_test_form", "select_test_item", "fill_test_field"}

func init() {
	if rdpenv.Dev {
		Permissions = append(Permissions, "type_test_digits")
	}
}

func FormMethod(m string) bool {
	return m == "open_test_form" || m == "select_test_item" || m == "fill_test_field" || m == "type_test_digits"
}

// Modes only remove permissions. Empty means the original explicit allow-list.
type Access struct {
	Mode     string `json:"access_mode,omitempty"`
	Isolated bool   `json:"isolated_lab,omitempty"`
}

func (a Access) Effective() string {
	if a.Mode == "" {
		return "standard"
	}
	return a.Mode
}

func (a Access) Caps(allow []string) ([]string, error) {
	mode := a.Effective()
	if mode != "observe" && mode != "standard" && !(mode == "development" && a.Isolated) {
		return nil, ErrDenied
	}
	caps, e := Caps(allow)
	if e != nil {
		return nil, e
	}
	if slices.Contains(caps, "run_report") && (!slices.Contains(caps, "run_task") || !slices.Contains(caps, "list_tasks")) {
		return nil, ErrDenied
	}
	if mode != "development" {
		caps = slices.DeleteFunc(caps, func(m string) bool {
			return FormMethod(m) || m == "check_dbgs" || m == "debug_toolkit" || m == "workspace_status" || m == "find_files" || rdpfiles.WorkMethod(m)
		})
	}
	if mode == "observe" {
		caps = slices.DeleteFunc(caps, func(m string) bool {
			switch m {
			case "status", "task_status", "list", "read", "list_1c", "list_tasks", "list_processes":
				return false
			}
			return true
		})
	}
	if slices.Contains(caps, "type_test_digits") && !slices.Contains(caps, "ensure_toolkit") {
		return nil, ErrDenied
	}
	return caps, nil
}

// Markers are intersected like optional capabilities. Neither endpoint
// dispatches them as methods. An older peer supplies no mode information.
func (a Access) Handshake(caps []string, pc bool) []string {
	if pc {
		return append(slices.Clone(caps), "mode_observe", "mode_standard", "mode_development")
	}
	return append(slices.Clone(caps), "mode_"+a.Effective())
}
func (a Access) Negotiated(l *Link) string {
	for _, v := range []string{"observe", "standard", "development"} {
		if l.Supports("mode_" + v) {
			if a.Effective() == "observe" || v == "observe" {
				return "observe"
			}
			if a.Effective() == "development" && v == "development" {
				return "development"
			}
			return "standard"
		}
	}
	return "legacy"
}

func Caps(allow []string) ([]string, error) {
	caps := []string{"status", "task_status"}
	for _, m := range allow {
		if !slices.Contains(Permissions, m) || slices.Contains(caps, m) {
			return nil, errors.New("invalid agent permission")
		}
		caps = append(caps, m)
	}
	return caps, nil
}
func (p *Profile) LoadPolicy(v any) error {
	path := filepath.Join(p.Dir, "policy.json")
	b, e := readSmall(path)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil || Decode([]byte(strings.TrimPrefix(string(b), "\ufeff")), v) != nil {
		return ErrProfile
	}
	return nil
}
