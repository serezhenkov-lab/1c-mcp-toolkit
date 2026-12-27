package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// One random value per task is a capability shared only by its participating
// clients. Never put the original in the queue, a card, the log or a response.
const taskMetaKey = "toolkit.local/task"

func taskDigest(raw string) string {
	if len(raw) != 64 {
		return ""
	}
	for _, c := range raw {
		if !(c >= 'a' && c <= 'f' || c >= '0' && c <= '9') {
			return ""
		}
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

const valueSchema = `
CREATE TABLE IF NOT EXISTS value_meta(
 id INTEGER PRIMARY KEY CHECK(id=1),since INTEGER NOT NULL,gap INTEGER NOT NULL DEFAULT 0, reason TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS value_calls(
 call_id TEXT PRIMARY KEY, task TEXT NOT NULL, daily_id INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS value_by_task ON value_calls(task,daily_id);
CREATE INDEX IF NOT EXISTS value_by_day ON value_calls(daily_id);
CREATE TABLE IF NOT EXISTS value_ratings(
 task TEXT NOT NULL, channel TEXT NOT NULL, tool TEXT NOT NULL, rating TEXT NOT NULL CHECK(rating IN ('helped','missing','workaround')),
 PRIMARY KEY(task,channel,tool)) WITHOUT ROWID;
CREATE TEMP TRIGGER IF NOT EXISTS value_move AFTER UPDATE OF daily_id ON main.calls
 WHEN NEW.daily_id IS NOT OLD.daily_id AND NEW.daily_id IS NOT NULL BEGIN
 UPDATE value_calls SET daily_id=NEW.daily_id WHERE call_id=NEW.id;
END;
CREATE TEMP TRIGGER IF NOT EXISTS value_late AFTER UPDATE OF daily_id ON main.daily_late
 WHEN NEW.daily_id IS NOT OLD.daily_id BEGIN
 UPDATE value_calls SET daily_id=NEW.daily_id WHERE call_id=NEW.id;
END;`

const maxValueCalls = 20000

// The task window is intentionally shorter than aggregate retention.
// A task can span days, tools and channels. Count only its surviving links.
func trimValue(tx *sql.Tx, now time.Time, maintenance, pressure bool) (bool, error) {
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM value_calls").Scan(&count); err != nil {
		return false, err
	}
	if count == 0 {
		return false, nil
	}
	var reason string
	if maintenance {
		floor := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -29).UnixNano()
		cut, err := tx.Exec(`DELETE FROM value_calls WHERE NOT EXISTS (SELECT 1 FROM daily d WHERE d.id=value_calls.daily_id AND d.day>=?)`, floor)
		if err != nil {
			return false, err
		}
		n, _ := cut.RowsAffected()
		count -= int(n)
		if n > 0 {
			if _, err = tx.Exec("UPDATE value_meta SET since=max(since,?)", floor); err != nil {
				return false, err
			}
			reason = "value_age"
		}
	}
	extra := count - maxValueCalls
	if pressure && count > 0 {
		extra = min(count, 128)
	}
	if extra > 0 {
		if _, err := tx.Exec("DELETE FROM value_calls WHERE rowid IN (SELECT rowid FROM value_calls ORDER BY rowid LIMIT ?)", extra); err != nil {
			return false, err
		}
		reason = "value_limit"
		if pressure {
			reason = "storage_pressure"
		}
	}
	if reason == "" {
		return false, nil
	}
	if _, err := tx.Exec(`DELETE FROM value_ratings AS r WHERE NOT EXISTS
 (SELECT 1 FROM value_calls v JOIN daily d ON d.id=v.daily_id WHERE v.task=r.task AND d.channel=r.channel AND d.tool=r.tool)`); err != nil {
		return false, err
	}
	// A normal expiry does not invalidate the remaining thirty days.
	loss := now.UnixNano()
	if reason == "value_age" {
		loss = now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -29).UnixNano() - 1
	}
	_, err := tx.Exec("UPDATE value_meta SET gap=?,reason=? WHERE gap<=?", loss, reason, loss)
	return true, err
}

type taskFeedback struct {
	Task    string `json:"task"`
	Channel string `json:"channel"`
	Tool    string `json:"tool"`
	Rating  string `json:"rating"`
}

func (h *callHistory) rate(ctx context.Context, f taskFeedback) int {
	digest := taskDigest(f.Task)
	if digest == "" || f.Channel == "" || f.Tool == "" || f.Tool == "unknown_tool" || (f.Rating != "helped" && f.Rating != "missing" && f.Rating != "workaround") {
		return 400
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return 503
	}
	defer tx.Rollback()
	info, ok := h.allowed()[f.Channel]
	if !ok || info.obsolete {
		return 404
	}
	// A binding change cannot transfer a rating to an unrelated owner. For
	// verified links use the binding of the most recent matching invocation.
	var key string
	err = tx.QueryRowContext(ctx, `SELECT d.channel FROM value_calls v JOIN daily d ON d.id=v.daily_id
 WHERE v.task=? AND d.channel IN (?,?) AND d.tool=? AND d.outcome!='active' AND d.day>=?
 ORDER BY d.day DESC,v.rowid DESC LIMIT 1`, digest, info.storageKey(f.Channel), info.linkedKey, f.Tool, time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -29).UnixNano()).Scan(&key)
	if err == sql.ErrNoRows {
		return 404
	}
	if err != nil {
		return 503
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO value_ratings(task,channel,tool,rating) VALUES(?,?,?,?)
 ON CONFLICT(task,channel,tool) DO UPDATE SET rating=excluded.rating`, digest, key, f.Tool, f.Rating); err != nil {
		return 503
	}
	if err = tx.Commit(); err != nil {
		return 503
	}
	return 200
}

// Accept one flat object, with exact keys and one string per field.
// A repeated channel or task must not silently replace a prior value.
func readValueRequest(body io.Reader, fields map[string]*string) bool {
	d := json.NewDecoder(body)
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		dst := fields[name]
		if err != nil || !ok || dst == nil {
			return false
		}
		value, err := d.Token()
		if *dst, ok = value.(string); err != nil || !ok {
			return false
		}
		delete(fields, name)
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

func (m *proxyMonitor) agentReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	if !m.usePassword || len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Sec-Fetch-Site")) != 0 {
		w.WriteHeader(403)
		return
	}
	if m.password == nil || m.history == nil || m.history.db == nil {
		w.WriteHeader(503)
		return
	}
	if len(r.Header.Values("Authorization")) != 1 || !m.authorized(r) {
		w.WriteHeader(401)
		return
	}
	if r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/json" {
		w.WriteHeader(400)
		return
	}
	var feedback taskFeedback
	var q valueFilter
	voting := r.URL.Path == "/ui/agent/feedback"
	fields := map[string]*string{"from": &q.From, "to": &q.To, "channel": &q.Channel, "project": &q.Project, "tool": &q.Tool}
	if voting {
		fields = map[string]*string{"task": &feedback.Task, "channel": &feedback.Channel, "tool": &feedback.Tool, "rating": &feedback.Rating}
	}
	if !readValueRequest(http.MaxBytesReader(w, r.Body, 2048), fields) {
		w.WriteHeader(400)
		return
	}
	if voting {
		status := m.history.rate(r.Context(), feedback)
		if status != 200 {
			w.WriteHeader(status)
			return
		}
		writeJSON(w, 200, object{"accepted": true})
		return
	}
	data, status := m.history.valueReport(r.Context(), q)
	if status != 200 {
		w.WriteHeader(status)
		return
	}
	writeJSON(w, 200, data)
}
