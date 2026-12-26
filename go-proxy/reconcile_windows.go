package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

func (j *journal) recoverySchema() error {
	for _, c := range [][2]string{{"file_channel", "target"}, {"file_channel", "revision"}, {"file_dispatch", "read_key"}, {"file_dispatch", "reason"}, {"file_dispatch", "receipt"}, {"file_dispatch", "ack_reaped"}} {
		var present bool
		if err := j.db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)", c[0], c[1]).Scan(&present); err != nil {
			return err
		}
		if !present {
			kind := " TEXT NOT NULL DEFAULT ''"
			if c[1] == "ack_reaped" {
				kind = " INTEGER NOT NULL DEFAULT 0"
			}
			if c[1] == "revision" {
				kind = " INTEGER NOT NULL DEFAULT 1"
			}
			if _, err := j.db.Exec("ALTER TABLE " + c[0] + " ADD COLUMN " + c[1] + kind); err != nil {
				return err
			}
		}
	}
	_, err := j.db.Exec(decisionSchema)
	return err
}

// Only literal projections and bounded sums over derived sets of digits.
// No table references, parameters, functions on application data or batches.
const alias = "[А-ЯЁA-Z_][А-ЯЁA-Z_0-9]{0,63}"
const literal = "ВЫБРАТЬ [0-9] КАК " + alias
const source = "\\(" + literal + "( ОБЪЕДИНИТЬ ВСЕ " + literal + ")*\\) КАК " + alias

var projection = regexp.MustCompile("^ВЫБРАТЬ ([0-9]{1,9})( КАК " + alias + ")?$")
var aggregate = regexp.MustCompile("^ВЫБРАТЬ СУММА\\(" + alias + "\\." + alias + " \\+ " + alias + "\\." + alias + "\\) КАК " + alias + " ИЗ " + source + "(, " + source + ")*$")

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
func readIdentity(tool string, args object) string {
	if tool != "execute_query" {
		return ""
	}
	if p := args["params"]; p != nil {
		m, ok := p.(object)
		if !ok || len(m) != 0 {
			return ""
		}
	}
	q, _ := args["query"].(string)
	if len(q) > 8192 {
		return ""
	}
	q = strings.ToUpper(strings.Join(strings.Fields(q), " "))
	if m := projection.FindStringSubmatch(q); m != nil {
		n := strings.TrimLeft(m[1], "0")
		return digest([]byte(tool + " " + n))
	}
	if strings.Count(q, ", ") > 6 || !aggregate.MatchString(q) {
		return ""
	}
	for _, part := range strings.Split(q, ", ") {
		k := strings.Count(part, " ОБЪЕДИНИТЬ ВСЕ ") + 1
		if k > 10 {
			return ""
		}

	}
	return digest([]byte(tool + " " + q))
}

func (l *lane) denied(j *job) string {
	if l.retired || l.parked || !l.registration.available(time.Now()) {
		return "consumer_unavailable"
	}
	if l.epoch != j.epoch {
		return "consumer_changed"
	}
	if l.pendingHTTP != "" && l.findLocked(l.pendingHTTP) == nil {
		return "reconciliation_required"
	}
	if l.blocked || l.slowLocked() {
		return "file_channel_blocked"
	}
	if len(l.diag.reviewed) > 0 && l.diag.reviewed[readIdentity(j.tool, j.args)] {
		return "file_repeat_blocked"
	}
	if l.restricted != "" {
		key := readIdentity(j.tool, j.args)
		if key == "" {
			return "file_channel_read_only"
		}
		if key == l.restricted {
			return "file_repeat_blocked"
		}
		// A residual sum can still consume resources. Only constant probes
		// are admitted while the previous computation has no final receipt.
		q, _ := j.args["query"].(string)
		if !projection.MatchString(strings.ToUpper(strings.Join(strings.Fields(q), " "))) {
			return "file_channel_read_only"
		}
	}
	return ""
}
func (l *lane) gateLocked(blocked bool, key string) {
	if l.blocked != blocked || l.restricted != key {
		close(l.changed)
		l.changed = make(chan struct{})
	}
	l.blocked, l.restricted = blocked, key
	l.available.Store(!blocked && key == "")
}
func (l *lane) gate(blocked bool, key string) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.gateLocked(blocked, key)
}

var uncertain = errors.New("file_dispatch_unresolved")
var invalid = errors.New("inconsistent_file_evidence")

func canonical(id string) bool { u, e := uuid.Parse(id); return e == nil && u.String() == id }
func plain(path string, dir bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.IsDir() != dir || (!dir && !info.Mode().IsRegular()) || info.Mode()&os.ModeSymlink != 0 {
		return invalid
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	flags, err := windows.GetFileAttributes(p)
	if err != nil {
		return err
	}
	if flags&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return invalid
	}
	return nil
}
func entries(dir string) ([]os.DirEntry, error) {
	if err := plain(dir, true); err != nil {
		return nil, err
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	list, err := f.ReadDir(1025)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(list) > 1024 {
		return nil, invalid
	}
	return list, nil
}
func exclusive(dir string) (windows.Handle, error) {
	path := filepath.Join(dir, "executor.lock")
	if err := plain(path, false); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
}

type evidence struct {
	sid, id, state, risk, key, hash, expires, reason, receipt string
	tracked, clean, reviewed                                  bool
	role, tool                                                string
	created                                                   int64
}

const fields = "session,id,state,risk,read_key,fingerprint,expires_at,reason,receipt,operation_id IS NOT NULL,cleaned,role,tool,created,EXISTS(SELECT 1 FROM file_review v WHERE v.channel=file_dispatch.channel AND v.id=file_dispatch.id AND v.session=file_dispatch.session)"

func (d *evidence) scan(r interface{ Scan(...any) error }) error {
	if err := r.Scan(&d.sid, &d.id, &d.state, &d.risk, &d.key, &d.hash, &d.expires, &d.reason, &d.receipt, &d.tracked, &d.clean, &d.role, &d.tool, &d.created, &d.reviewed); err != nil {
		return err
	}
	if !canonical(d.sid) || !canonical(d.id) || (d.role != "active" && d.role != "control") {
		return invalid
	}
	return nil
}
func (d evidence) pending() bool { return d.state == "published" || d.state == "intent" }
func (l *lane) outstanding() ([]evidence, error) {
	rows, err := l.files.db.Query("SELECT "+fields+" FROM file_dispatch WHERE channel=? AND cleaned=0 LIMIT 65", l.name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []evidence
	for rows.Next() {
		var d evidence
		if err = d.scan(rows); err != nil {
			return nil, err
		}
		if len(result) >= 64 {
			return nil, invalid
		}
		result = append(result, d)
	}
	return result, rows.Err()
}

func (l *lane) notify(id string, out object) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if cmd := l.findLocked(id); cmd != nil {
		if ms, ok := out["execution_ms"]; ok {
			out["diagnostics"] = object{"execution_ms": ms}
			delete(out, "execution_ms")
		}
		cmd.done <- out
		l.removeLocked(cmd)
	}
}
func (l *lane) receipt(d evidence, body object, hash string) error {
	if body["id"] != d.id {
		return invalid
	}
	if _, ok := body["success"].(bool); !ok {
		return invalid
	}
	if _, ok := body["lifecycle_event"]; ok {
		return invalid
	}
	var err error
	delete(body, "file_ack_version")
	if d.receipt != "" {
		if hash == d.receipt && d.reason != "conflict" {
			return nil
		}
		_, err = l.files.db.Exec("UPDATE file_dispatch SET reason='conflict',state='unknown',cleaned=0 WHERE channel=? AND id=?", l.name, d.id)
		if err != nil {
			return err
		}
		l.fileEvent(d, callEvent{Stage: "conflict", Receipt: "unknown"})
		return invalid
	}
	if !d.pending() && (d.state != "unknown" || d.reason != "delivery_unknown") {
		return invalid
	}
	delete(body, "id")
	tx, err := l.files.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var summary object
	if d.tracked {
		// Only transport loss can be refined by a late receipt.
		if _, err = tx.Exec("UPDATE operations SET state='running' WHERE id=? AND channel=? AND state='unknown' AND error_code IN ('executor_restarted','delivery_unknown') AND result IS NULL", d.id, l.name); err != nil {
			return err
		}
		if summary, err = finishOperation(tx, d.id, body); err != nil {
			return err
		}
	}
	state, reason := "finished", ""
	if body["lifecycle_outcome"] == "unknown" {
		state, reason = "unknown", "execution_unknown"
	}
	if err = requireTransition(tx.Exec("UPDATE file_dispatch SET state=?,reason=?,receipt=?,updated=unixepoch() WHERE channel=? AND session=? AND id=? AND state=? AND receipt=''", state, reason, hash, l.name, d.sid, d.id, d.state)); err != nil {
		return err
	}
	if err = commitReceipt(tx, body, summary); err != nil {
		return err
	}
	l.contact(d.id, "received")
	l.fileEvent(d, committedReceipt(body, d.tracked))
	l.notify(d.id, body)
	return nil
}
func (l *lane) cleanup(d evidence, prefix string) error {
	for _, suffix := range []string{".running", ".withdrawn", ".lifecycle.json", ".fence.json", ".response.json"} {
		if err := os.Remove(prefix + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if d.clean {
		return nil
	}
	return l.files.cleaned(l.name, d.sid, d.id)
}

func matches(path, hash string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil {
		return err
	}
	if len(b) > 1<<20 || digest(b) != hash {
		return invalid
	}
	return nil
}
func marker(path, channel, sid, id string) error {
	m, err := readObject(path, 4096)
	if err != nil {
		return err
	}
	if len(m) != 4 || m["version"] != json.Number("1") || m["channel"] != channel || m["session"] != sid || m["id"] != id {
		return invalid
	}
	return nil
}

// Inspect a complete directory snapshot. Re-read under executor.lock before
// inferring loss or withdrawing anything. Never use an empty glob as proof.
func (l *lane) inspect(dir string, records []evidence, fenced bool) (bool, error) {
	list, err := entries(dir)
	if err != nil {
		return false, err
	}
	return l.inspectSnapshot(dir, records, fenced, list, "")
}

// A claim can rename the request after ReadDir but before Lstat. Refresh
// once, only for that pending request. Absence alone never proves a claim.
func (l *lane) inspectSnapshot(dir string, records []evidence, fenced bool, list []os.DirEntry, claimed string) (bool, error) {
	var err error
	sid := filepath.Base(dir)
	known := map[string]evidence{}
	for _, d := range records {
		if d.sid == sid {
			known[d.id] = d
		}
	}
	files := map[string]bool{}
	for _, entry := range list {
		name := entry.Name()
		id, ext, _ := strings.Cut(name, ".")
		switch strings.ToLower(ext) {
		case "ack.received":
			if !canonical(id) || ext != "ack.received" {
				return false, invalid
			}
			if err = l.reapAck(dir, id); err != nil {
				return false, err
			}
		case "running", "request.json", "withdrawn", "response.json", "lifecycle.json", "fence.json":
			if !canonical(id) || ext != strings.ToLower(ext) {
				return false, invalid
			}
			if err = plain(filepath.Join(dir, name), false); err != nil {
				if ext == "request.json" && claimed == "" && !fenced && dir == l.directory &&
					known[id].pending() && errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
					for _, prior := range list {
						if prior.Name() != name && strings.HasPrefix(prior.Name(), id+".") {
							return false, err
						}
					}
					fresh, e := entries(dir)
					if e != nil {
						return false, e
					}
					return l.inspectSnapshot(dir, records, fenced, fresh, id)
				}
				return false, err
			}
			if _, ok := known[id]; !ok {
				var d evidence
				if err = d.scan(l.files.db.QueryRow("SELECT "+fields+" FROM file_dispatch WHERE channel=? AND session=? AND id=?", l.name, sid, id)); err != nil {
					return false, invalid
				}
				if !d.clean || d.receipt == "" || ext != "response.json" {
					return false, invalid
				}
				known[id] = d
			}
			files[name] = true
		default:
			if strings.HasSuffix(strings.ToLower(name), ".request.json") {
				return false, invalid
			}
		}
	}
	if claimed != "" {
		if !files[claimed+".running"] || files[claimed+".request.json"] {
			return false, uncertain
		}
		if err = matches(filepath.Join(dir, claimed+".running"), known[claimed].hash); err != nil {
			return false, err
		}
	}
	expired := false
	for _, d := range known {
		prefix := filepath.Join(dir, d.id)
		has := func(s string) bool { return files[d.id+s] }
		req, run, withdrawn := has(".request.json"), has(".running"), has(".withdrawn")
		if req && (run || withdrawn || has(".response.json") || has(".fence.json") || has(".lifecycle.json")) || withdrawn && (run || has(".response.json") || has(".fence.json") || has(".lifecycle.json")) {
			return false, invalid
		}
		if d.reason == "conflict" {
			return false, invalid
		}
		if has(".response.json") {
			if d.receipt == "" {
				if !run || !has(".fence.json") {
					return false, invalid
				}
				if err = matches(prefix+".running", d.hash); err != nil {
					return false, err
				}
				if err = marker(prefix+".fence.json", l.name, sid, d.id); err != nil {
					return false, err
				}
			}
			raw, e := readBytes(prefix+".response.json", 32<<20)
			if e != nil {
				return false, e
			}
			out, e := decodeObject(raw)
			if e != nil {
				return false, e
			}
			hash, e := receiptDigest(out, raw)
			if e != nil {
				return false, e
			}
			if err = l.receipt(d, out, hash); err != nil {
				return false, err
			}
			d.receipt = hash
			if err = l.acknowledge(d, prefix); err != nil {
				return false, err
			}
			if out["lifecycle_outcome"] != "unknown" {
				if err = l.cleanup(d, prefix); err != nil {
					return false, err
				}
			}
			continue
		}
		if d.receipt != "" && !d.clean {
			if err = l.acknowledge(d, prefix); err != nil {
				return false, err
			}
		}
		if d.state == "finished" || d.reason == "withdrawn" {
			if req {
				return false, invalid
			}
			if err = l.cleanup(d, prefix); err != nil {
				return false, err
			}
			continue
		}
		if run && has(".fence.json") && d.pending() {
			if err = marker(prefix+".fence.json", l.name, sid, d.id); err != nil {
				return false, err
			}
			l.contact(d.id, "claimed")
		}
		if has(".lifecycle.json") && d.pending() {
			event, e := readObject(prefix+".lifecycle.json", 4096)
			if e != nil {
				return false, e
			}
			if !d.tracked || event["id"] != d.id || event["lifecycle_event"] == nil {
				return false, invalid
			}
			if l.files.observe(d.id, event) {
				l.fileEvent(d, lifecycleEvent(event))
			}
		}
		if !d.pending() {
			if d.reason != "delivery_unknown" || !run || !has(".fence.json") {
				return false, uncertain
			}
			if err = matches(prefix+".running", d.hash); err != nil {
				return false, err
			}
			if err = marker(prefix+".fence.json", l.name, sid, d.id); err != nil {
				return false, err
			}
			continue
		}
		if dir != l.directory {
			return false, invalid
		}
		until, e := time.Parse("20060102150405", d.expires)
		if e != nil {
			return false, invalid
		}
		l.mutex.Lock()
		cmd := l.findLocked(d.id)
		released := cmd != nil && cmd.epoch != l.epoch
		if cmd != nil {
			until = cmd.deadline
		}
		l.mutex.Unlock()
		// A released registration invalidates a pending publication. The
		// no-replace rename below still has to beat the actual executor.
		withdraw := (l.resetting || released) && (req || withdrawn)
		if !withdraw && !l.resetting && time.Now().Before(until) {
			if cmd == nil || (!req && !run) {
				return false, uncertain
			}
			continue
		}
		// A successful no-replace rename proves the executor did not win
		// the claim. Never infer that from a missing request.
		if !withdraw {
			expired = true
		}
		if !fenced && !withdraw {
			continue
		}
		if req || withdrawn {
			if req {
				if err = matches(prefix+".request.json", d.hash); err != nil {
					return false, err
				}
				if err = moveRequest(context.Background(), prefix+".request.json", prefix+".withdrawn"); err != nil {
					return false, err
				}
			}
			if err = matches(prefix+".withdrawn", d.hash); err != nil {
				return false, err
			}
			for _, suffix := range []string{".request.json", ".running", ".fence.json", ".response.json", ".lifecycle.json"} {
				if _, e = os.Lstat(prefix + suffix); !errors.Is(e, os.ErrNotExist) {
					return false, invalid
				}
			}
			if err = l.resolve(d, true); err != nil {
				return false, err
			}
		} else {
			if !run || !has(".fence.json") {
				return false, uncertain
			}
			if err = matches(prefix+".running", d.hash); err != nil {
				return false, err
			}
			if err = marker(prefix+".fence.json", l.name, sid, d.id); err != nil {
				return false, err
			}
			if err = l.resolve(d, false); err != nil {
				return false, err
			}
		}
	}
	return expired, nil
}

func (l *lane) resolve(d evidence, withdraw bool) error {
	tx, err := l.files.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state, reason := "unknown", "delivery_unknown"
	out := failure(reason)
	if withdraw {
		state, reason = "cancelled", "withdrawn"
		out = failure("expired_before_claim")
		out["started"] = false
	}
	out["command_id"] = d.id
	if d.tracked {
		if withdraw {
			if _, err = tx.Exec("UPDATE operations SET state='running' WHERE id=? AND state='unknown' AND error_code IN ('executor_restarted','delivery_unknown')", d.id); err != nil {
				return err
			}
			if _, err = finishOperation(tx, d.id, out); err != nil {
				return err
			}
		} else if err = requireTransition(tx.Exec("UPDATE operations SET state='unknown',error_code='delivery_unknown',updated=unixepoch('subsec') WHERE id=? AND channel=? AND (state IN ('running','awaiting_approval') OR (state='unknown' AND error_code IN ('executor_restarted','delivery_unknown')))", d.id, l.name)); err != nil {
			return err
		}
	}
	if err = requireTransition(tx.Exec("UPDATE file_dispatch SET state=?,reason=?,updated=unixepoch() WHERE channel=? AND session=? AND id=? AND state=?", state, reason, l.name, d.sid, d.id, d.state)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	l.fileEvent(d, callEvent{Stage: reason})
	l.notify(d.id, out)
	return nil
}

func pointer(dir, channel string) (string, error) {
	path := filepath.Join(dir, "current.json")
	if err := plain(path, false); err != nil {
		return "", err
	}
	m, err := readObject(path, 4096)
	if err != nil {
		return "", err
	}
	sid, _ := m["session"].(string)
	if !canonical(sid) || m["channel"] != channel || m["version"] != json.Number("1") {
		return "", invalid
	}
	return sid, nil
}
func checkSession(dir, channel string) error {
	if err := plain(dir, true); err != nil {
		return err
	}
	path := filepath.Join(dir, "session.json")
	if err := plain(path, false); err != nil {
		return err
	}
	m, err := readObject(path, 4096)
	if err != nil {
		return err
	}
	if m["channel"] != channel || m["version"] != json.Number("1") {
		return invalid
	}
	return nil
}
func (l *lane) rotate(dir, sid, target string) error {
	old := filepath.Join(dir, sid)
	if target == "" {
		target = uuid.NewString()
		if err := requireTransition(l.files.db.Exec("UPDATE file_channel SET target=? WHERE channel=? AND session=? AND target=''", target, l.name, sid)); err != nil {
			return err
		}
	}
	if !canonical(target) || target == sid {
		return invalid
	}
	actual, err := pointer(dir, l.name)
	if err != nil || (actual != sid && actual != target) {
		return invalid
	}
	next := filepath.Join(dir, target)
	// Invalidate the old debugger before exposing a new generation.
	oldFiles, e := entries(old)
	if e != nil {
		return e
	}
	for _, entry := range oldFiles {
		if strings.HasPrefix(entry.Name(), "debug-") && canonical(strings.TrimPrefix(entry.Name(), "debug-")) {
			binding := filepath.Join(old, entry.Name())
			if e = plain(binding, true); e != nil {
				return e
			}
			if e = os.Remove(filepath.Join(binding, "active")); e != nil && !errors.Is(e, os.ErrNotExist) {
				return e
			}
		}
	}
	if actual == sid {
		if err = checkSession(old, l.name); err != nil {
			return err
		}
		if err = os.Mkdir(next, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		list, e := entries(next)
		if e != nil {
			return e
		}
		for _, entry := range list {
			if entry.Name() == "session.json" {
				if e = checkSession(next, l.name); e != nil {
					return e
				}
			} else if !strings.HasPrefix(entry.Name(), ".publish-") {
				return invalid
			}
		}
		if err = publish(filepath.Join(next, "session.json"), object{"version": 1, "channel": l.name, "file_ack_version": 1}); err != nil {
			return err
		}
		if err = publish(filepath.Join(old, "retired-current.json"), object{"version": 1, "channel": l.name, "session": sid}); err != nil {
			return err
		}
		if err = publish(filepath.Join(dir, "current.json"), object{"version": 1, "channel": l.name, "session": target}); err != nil {
			return err
		}
	}
	if err = checkSession(next, l.name); err != nil {
		return err
	}
	if _, err = l.inspect(next, nil, true); err != nil {
		return err
	}
	if err = os.Remove(filepath.Join(old, "session.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = requireTransition(l.files.db.Exec("UPDATE file_channel SET session=target,target='',generation=generation+1 WHERE channel=? AND session=? AND target=?", l.name, sid, target)); err != nil {
		return err
	}
	l.mutex.Lock()
	l.directory = next
	l.epoch++
	close(l.changed)
	l.changed = make(chan struct{})
	l.mutex.Unlock()
	return nil
}

func (l *lane) reconcile(root string, j *journal) error {
	return l.reconcileFiles(root, j, nil)
}

// Only the idle polling experiment requests a snapshot. It is valid for
// this pass under owner, never for the next tick or a new dispatch.
type fileCycleSnapshot struct {
	records []evidence
}

func (l *lane) reconcileFiles(root string, j *journal, snapshot *fileCycleSnapshot) error {
	l.owner.Lock()
	defer l.owner.Unlock()
	l.mutex.Lock()
	if l.retired {
		l.mutex.Unlock()
		return nil
	}
	l.diag.ioSince = time.Now()
	l.mutex.Unlock()
	err := l.collectFiles(root, j, snapshot)
	return l.publishFileDiagnostics(j, err, snapshot)
}
func (l *lane) cycle(root string, j *journal) error {
	return l.collectFiles(root, j, nil)
}
func (l *lane) collectFiles(root string, j *journal, snapshot *fileCycleSnapshot) error {
	dir := filepath.Join(root, l.name)
	if err := plain(dir, true); err != nil {
		return err
	}
	var sid, target string
	err := j.db.QueryRow("SELECT session,target FROM file_channel WHERE channel=?", l.name).Scan(&sid, &target)
	if errors.Is(err, sql.ErrNoRows) {
		if err = l.startSession(root, j); err != nil {
			return err
		}
		sid = filepath.Base(l.directory)
	} else if err != nil {
		return err
	}
	actual, err := pointer(dir, l.name)
	if err != nil || !canonical(sid) || actual != sid && actual != target {
		return invalid
	}
	if err = checkSession(filepath.Join(dir, actual), l.name); err != nil {
		// TASK-024 removed the session marker on a clean shutdown. Only
		// restore an empty, fully settled directory under the executor fence.
		if !errors.Is(err, os.ErrNotExist) || l.directory != "" || target != "" {
			return err
		}
		handle, e := exclusive(dir)
		if e != nil {
			return e
		}
		defer windows.CloseHandle(handle)
		folder := filepath.Join(dir, actual)
		list, e := entries(folder)
		if e != nil || len(list) != 0 {
			return uncertain
		}
		var active bool
		if e = j.db.QueryRow("SELECT EXISTS(SELECT 1 FROM file_dispatch WHERE channel=? AND cleaned=0)", l.name).Scan(&active); e != nil || active {
			return uncertain
		}
		if e = publish(filepath.Join(folder, "session.json"), object{"version": 1, "channel": l.name, "file_ack_version": 1}); e != nil {
			return e
		}
	}
	l.mutex.Lock()
	l.files = j
	l.directory = filepath.Join(dir, sid)
	l.mutex.Unlock()
	records, err := l.outstanding()
	if err != nil {
		return err
	}
	dirs := map[string]bool{}
	for _, d := range records {
		if d.sid != sid {
			dirs[d.sid] = true
		}
	}
	// Inspect a bounded slice of retired history even after successful cleanup.
	if time.Now().After(l.nextAudit) {
		var h string
		err = j.db.QueryRow("SELECT session FROM file_dispatch WHERE channel=? AND session<>? AND session>? AND cleaned=1 AND NOT EXISTS (SELECT 1 FROM retired_session r WHERE r.channel=file_dispatch.channel AND r.session=file_dispatch.session) ORDER BY session LIMIT 1", l.name, sid, l.history).Scan(&h)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if h != "" {
			if !canonical(h) {
				return invalid
			}
			dirs[h] = true
		}
		l.history = h
		l.nextAudit = time.Now().Add(time.Second)
	}
	// A conflict in history must close admission, but must not prevent
	// collection of a receipt for a command already in flight.
	expired, err := l.inspect(l.directory, records, false)
	var problem error
	for h := range dirs {
		if _, e := l.inspect(filepath.Join(dir, h), records, false); e != nil {
			problem = e
		}
	}
	if err != nil {
		return err
	}
	if problem != nil {
		return problem
	}
	needsRotation := target != ""
	for _, d := range records {
		if d.sid == sid && d.reason == "delivery_unknown" {
			needsRotation = true
		}
	}
	if expired || needsRotation {
		l.mutex.Lock()
		l.diag.reason = "reconciling"
		l.gateLocked(true, "")
		l.mutex.Unlock()
		if !l.localRecovery {
			return uncertain
		}
		handle, e := exclusive(dir)
		if e != nil {
			return e
		}
		defer windows.CloseHandle(handle)
		if p, e := pointer(dir, l.name); e != nil || p != actual {
			return invalid
		}
		records, err = l.outstanding()
		if err != nil {
			return err
		}
		if _, err = l.inspect(l.directory, records, true); err != nil {
			return err
		}
		records, err = l.outstanding()
		if err != nil {
			return err
		}
		rotate := target != ""
		for _, d := range records {
			if d.pending() {
				return uncertain
			}
			if d.sid == sid && d.reason == "delivery_unknown" {
				rotate = true
			}
		}
		if rotate {
			if _, err = l.inspect(l.directory, records, true); err != nil {
				return err
			}
			if err = l.rotate(dir, sid, target); err != nil {
				return err
			}
		}
	}
	records, err = l.outstanding()
	if err != nil {
		return err
	}
	key := ""
	for _, d := range records {
		if d.state != "unknown" || (d.reviewed && d.reason == "delivery_unknown") {
			continue
		}
		if !l.localRecovery || key != "" || d.reason != "delivery_unknown" || d.key == "" || d.risk != "constant_read" {
			return uncertain
		}
		key = d.key
	}
	l.gate(false, key)
	if snapshot != nil {
		snapshot.records = records
	}
	return nil
}

func (l *lane) serveFiles(ctx context.Context, root string, j *journal) {
	for ctx.Err() == nil {
		delay := 100 * time.Millisecond
		if err := l.reconcile(root, j); err != nil {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
