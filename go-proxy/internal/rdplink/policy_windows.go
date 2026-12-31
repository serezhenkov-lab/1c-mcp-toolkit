package rdplink

import (
	"encoding/hex"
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

// ConfirmedAccess is called only after both owners have opted into the new
// pairing flow. Never infer this policy from presence of a legacy peer file.
// Exchange folders are siblings of the protected profile, scoped by both
// certificates, role and environment. No roots come from the remote peer.
func ConfirmedAccess(peer *Peer) (Access, Roots, error) {
	if !peer.Trusted() {
		return Access{}, Roots{}, ErrDenied
	}
	id := peer.PairID()
	base := peer.profile.Dir + "-Exchange"
	dir := filepath.Join(base, id)
	r := Roots{Send: filepath.Join(dir, "send"), Receive: filepath.Join(dir, "receive"), Logs: filepath.Join(dir, "logs")}
	for _, path := range []string{base, dir, r.Send, r.Receive, r.Logs} {
		if privateDir(path) != nil {
			return Access{}, Roots{}, ErrProfile
		}
	}
	return Access{ConfirmedPair: id}, r, nil
}

// Validate the fixed layout and the owner ACL on reopen as well as at setup.
// Do not redirect a confirmed grant to paths from an edited configuration.
func (a Access) CheckRoots(peer *Peer, roots Roots) bool {
	if !a.Matches(peer) {
		return false
	}
	if a.ConfirmedPair == "" {
		return true
	}
	_, expected, err := ConfirmedAccess(peer)
	return err == nil && roots == expected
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
	Mode          string `json:"access_mode,omitempty"`
	Isolated      bool   `json:"isolated_lab,omitempty"`
	ConfirmedPair string `json:"confirmed_pair_v1,omitempty"`
}

// Matches never derives a grant from a trusted certificate alone. A policy for
// one confirmed pair cannot follow the alias when another PC is bound.
func (a Access) Matches(peer *Peer) bool {
	return peer.Trusted() && (a.ConfirmedPair == "" || a.ConfirmedPair == peer.PairID())
}

func (a Access) AllowsDebug(l *Link) bool {
	if a.ConfirmedPair != "" {
		return l.Supports(confirmedBundle)
	}
	return a.Negotiated(l) == "development"
}

func (a Access) WorkspaceEnabled() bool {
	return a.ConfirmedPair != "" || a.Mode == "development" && a.Isolated
}

// This list is versioned: adding a method to Permissions (including Dev
// methods) must never add that method to an existing owner's consent.
var confirmedMethods = []string{
	"list", "read", "upload", "download", "workspace_status", "find_files", "copy_file", "move_file", "archive_files",
	"list_1c", "start_1c", "ensure_toolkit", "check_dbgs", "debug_toolkit",
	"list_tasks", "run_task", "run_report", "list_processes", "stop_process",
}

func (a Access) Effective() string {
	if a.Mode == "" {
		return "standard"
	}
	return a.Mode
}

func (a Access) Caps(allow []string) ([]string, error) {
	if a.ConfirmedPair != "" {
		id, err := hex.DecodeString(a.ConfirmedPair)
		if err != nil || len(id) != 32 || a.Mode != "" || a.Isolated || len(allow) != 0 {
			return nil, ErrDenied
		}
		return Caps(confirmedMethods)
	}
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
	if a.ConfirmedPair != "" {
		return append(slices.Clone(caps), "mode_standard", confirmedBundle)
	}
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
