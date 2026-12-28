// Package rdpreport implements declarative reports over pinned, synthetic CSV.
// The only interpreter is the row filter below. Neither a path nor executable
// text is accepted from the caller. Private input names stay on the terminal.
package rdpreport

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	identifier         = regexp.MustCompile("^[a-z][a-z0-9_]{0,31}$")
	version            = regexp.MustCompile("^[1-9][0-9]{0,5}([.][0-9]{1,5}){0,2}$")
	digest             = regexp.MustCompile("^[0-9a-f]{64}$")
	ErrCatalog         = errors.New("invalid_catalog")
	ErrVersionConflict = errors.New("version_conflict")

	ErrField    = errors.New("invalid_task_parameter")
	ErrRequired = errors.New("missing_task_parameter")
	ErrExtra    = errors.New("unknown_task_parameter")
	ErrInput    = errors.New("report_input_changed")
	ErrAction   = errors.New("unsupported_action")
)

const Action = "filter_csv_v1"
const MaxBytes = 64 << 10

// These roles are part of the action, not names hard-coded in the MCP schema.
type Field struct {
	Name    string          `json:"name"`
	Role    string          `json:"role"`
	Type    string          `json:"type"`
	Choices []string        `json:"choices,omitempty"`
	Min     int             `json:"min,omitempty"`
	Max     int             `json:"max,omitempty"`
	Default json.RawMessage `json:"default,omitempty"`
}
type Descriptor struct {
	ID       string  `json:"task"`
	Version  string  `json:"version"`
	Action   string  `json:"action"`
	Fields   []Field `json:"fields"`
	Result   string  `json:"result"`
	Revision string  `json:"revision,omitempty"`
}
type Definition struct {
	Descriptor
	Input string `json:"input"`
	SHA   string `json:"sha256"`
}
type Values struct {
	Level   string `json:"level"`
	Limit   int    `json:"limit"`
	Summary bool   `json:"summary"`
}
type Request struct {
	Task     string `json:"task"`
	Version  string `json:"version"`
	Revision string `json:"revision"`
	Values   Values `json:"values"`
}
type Invocation struct {
	ID      string  `json:"id"`
	Request Request `json:"report"`
}

func (r Request) Fingerprint() string {
	b, _ := json.Marshal(r)
	return Sum(b)
}

type Result struct {
	Version  string `json:"version"`
	Steps    int    `json:"steps"`
	Runs     int    `json:"runs"`
	Complete bool   `json:"complete"`
	Rows     int    `json:"rows"`
	SHA      string `json:"sha256,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

func (r Result) Valid() bool {
	if !ValidVersion(r.Version) || r.Runs < 0 || r.Runs > 1 || r.Steps < 0 || r.Steps > 3 || r.Rows < 0 || r.Rows > 100 {
		return false
	}
	if r.Steps == 3 {
		return r.Runs == 1 && digest.MatchString(r.SHA) && r.Reason == ""
	}
	if r.SHA != "" || r.Rows != 0 || r.Complete || (r.Steps == 2) != (r.Runs == 1) {
		return false
	}
	switch r.Reason {
	case "", "report_input_changed", "access_changed", "report_output_failed", "invalid_report_data", "unknown_task_version":
		return true
	}
	return false
}

func ValidVersion(s string) bool { return version.MatchString(s) }
func ValidID(s string) bool {
	return identifier.MatchString(s) && s != "demo_bat" && s != "demo_powershell"
}
func (f Field) set(v *Values, raw json.RawMessage) error {
	if len(raw) == 0 || len(raw) > 80 || string(bytes.TrimSpace(raw)) == "null" {
		return ErrField
	}
	switch f.Role {
	case "level":
		if json.Unmarshal(raw, &v.Level) != nil || !slices.Contains(f.Choices, v.Level) {
			return ErrField
		}
	case "limit":
		if json.Unmarshal(raw, &v.Limit) != nil || v.Limit < f.Min || v.Limit > f.Max {
			return ErrField
		}
	case "summary":
		if json.Unmarshal(raw, &v.Summary) != nil {
			return ErrField
		}
	default:
		return ErrField
	}
	return nil
}
func (d Descriptor) Validate() error {
	if d.Action != Action {
		return ErrAction
	}
	if !ValidID(d.ID) || !ValidVersion(d.Version) || !digest.MatchString(d.Revision) || d.Result != "csv" || len(d.Fields) != 3 {
		return ErrCatalog
	}
	names, roles := map[string]bool{}, map[string]bool{}
	for _, f := range d.Fields {
		if !identifier.MatchString(f.Name) || names[f.Name] || roles[f.Role] {
			return ErrCatalog
		}
		names[f.Name], roles[f.Role] = true, true
		if f.Role != "level" && len(f.Choices) > 0 || f.Role != "limit" && (f.Min != 0 || f.Max != 0) {
			return ErrCatalog
		}
		switch f.Role {
		case "level":
			if f.Type != "enum" || len(f.Choices) == 0 || len(f.Choices) > 8 {
				return ErrCatalog
			}
			for i, c := range f.Choices {
				if !identifier.MatchString(c) || slices.Contains(f.Choices[:i], c) {
					return ErrCatalog
				}
			}
		case "limit":
			if f.Type != "integer" || f.Min < 1 || f.Min > f.Max || f.Max > 100 {
				return ErrCatalog
			}
		case "summary":
			if f.Type != "boolean" {
				return ErrCatalog
			}
		default:
			return ErrCatalog
		}
		if f.Default != nil && f.set(&Values{}, f.Default) != nil {
			return ErrCatalog
		}
	}
	return nil
}
func (d Definition) Compile() (Descriptor, error) {
	if d.Revision != "" || !digest.MatchString(d.SHA) || !strings.HasSuffix(d.Input, ".csv") || len(d.Input) > 180 || strings.ContainsAny(d.Input, "/\\:") {
		return Descriptor{}, ErrCatalog
	}
	b, err := json.Marshal(d)
	if err != nil {
		return Descriptor{}, ErrCatalog
	}
	h := sha256.Sum256(b)
	d.Revision = hex.EncodeToString(h[:])
	return d.Descriptor, d.Validate()
}
func (d Descriptor) Bind(params map[string]json.RawMessage) (Request, error) {
	if err := d.Validate(); err != nil {
		return Request{}, err
	}
	q := Request{Task: d.ID, Version: d.Version, Revision: d.Revision}
	used := 0
	for _, f := range d.Fields {
		raw, ok := params[f.Name]
		if !ok {
			raw = f.Default
			if raw == nil {
				return Request{}, ErrRequired
			}
		} else {
			used++
		}
		if err := f.set(&q.Values, raw); err != nil {
			return Request{}, err
		}
	}
	if used != len(params) {
		return Request{}, ErrExtra
	}
	return q, nil
}
func (d Descriptor) Matches(q Request) bool {
	if d.Validate() != nil || q.Task != d.ID || q.Version != d.Version || q.Revision != d.Revision {
		return false
	}
	for _, f := range d.Fields {
		if f.Role == "level" && !slices.Contains(f.Choices, q.Values.Level) || f.Role == "limit" && (q.Values.Limit < f.Min || q.Values.Limit > f.Max) {
			return false
		}
	}
	return true
}
func Sum(data []byte) string { h := sha256.Sum256(data); return hex.EncodeToString(h[:]) }

// Accept exactly level,number per line. Reject formulas, quoting, extra
// columns, malformed lines and oversized files, even in unselected rows.
func Render(data []byte, q Request) ([]byte, Result, error) {
	if len(data) == 0 || len(data) > MaxBytes || !identifier.MatchString(q.Values.Level) || q.Values.Limit < 1 || q.Values.Limit > 100 {
		return nil, Result{}, ErrInput
	}
	var b bytes.Buffer
	total := 0
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		level, num, ok := strings.Cut(strings.TrimSuffix(line, "\r"), ",")
		id, e := strconv.ParseUint(num, 10, 32)
		if !ok || !identifier.MatchString(level) || e != nil || strconv.FormatUint(id, 10) != num {
			return nil, Result{}, ErrInput
		}
		if level == q.Values.Level {
			total++
			if total <= q.Values.Limit {
				fmt.Fprintf(&b, "%s,%s\n", level, num)
			}
		}
	}
	n := min(total, q.Values.Limit)
	if q.Values.Summary {
		fmt.Fprintf(&b, "# rows=%d complete=%t\n", n, n == total)
	}
	return b.Bytes(), Result{Version: q.Version, Runs: 1, Steps: 2, Complete: n == total, Rows: n, SHA: Sum(b.Bytes())}, nil
}
