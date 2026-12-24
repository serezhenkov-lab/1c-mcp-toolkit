package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

type historyLimits struct {
	age                 time.Duration
	count, pages, queue int
}

var defaultLimits = historyLimits{30 * 24 * time.Hour, 100000, 32768, 4096}

type callHistory struct {
	db         *sql.DB
	scope      map[string]channelInfo
	extra      atomic.Pointer[map[string]channelInfo]
	limits     historyLimits
	events     chan callEvent
	stop, done chan struct{}
	gap        atomic.Int64
}

const historySchema = `
PRAGMA auto_vacuum=INCREMENTAL;
PRAGMA journal_mode=DELETE;
PRAGMA busy_timeout=1000;
CREATE TABLE IF NOT EXISTS coverage (
 id INTEGER PRIMARY KEY CHECK(id=1), since INTEGER NOT NULL, gap INTEGER DEFAULT 0,
 dirty INTEGER DEFAULT 0, version TEXT DEFAULT '');
CREATE TABLE IF NOT EXISTS calls (
 id TEXT PRIMARY KEY, started INTEGER NOT NULL, channel TEXT NOT NULL, project TEXT NOT NULL,
 tool TEXT NOT NULL, outcome TEXT NOT NULL, duration INTEGER, job TEXT, session TEXT, operation TEXT,
 record BLOB NOT NULL CHECK(length(record)<=8192));
CREATE INDEX IF NOT EXISTS by_start ON calls(started DESC,id DESC);
CREATE INDEX IF NOT EXISTS by_channel ON calls(channel,started DESC,id DESC);
CREATE INDEX IF NOT EXISTS by_project ON calls(project);
CREATE INDEX IF NOT EXISTS by_tool ON calls(tool);
CREATE INDEX IF NOT EXISTS by_outcome ON calls(outcome);
CREATE INDEX IF NOT EXISTS by_operation ON calls(channel,operation);
CREATE INDEX IF NOT EXISTS by_job ON calls(channel,job,session);
CREATE TABLE IF NOT EXISTS channel_actions (
 id INTEGER PRIMARY KEY, started INTEGER NOT NULL, channel TEXT NOT NULL,
 action TEXT NOT NULL, forms INTEGER NOT NULL, queued INTEGER NOT NULL,
 awaiting INTEGER NOT NULL, outcome TEXT NOT NULL);
UPDATE channel_actions SET outcome='unknown' WHERE outcome='pending';
CREATE TRIGGER IF NOT EXISTS limit_channel_actions AFTER INSERT ON channel_actions
BEGIN
 DELETE FROM channel_actions WHERE outcome!='pending' AND id<=NEW.id-10000;
END;
`

func openHistory(path string, scope map[string]channelInfo, limits historyLimits) *callHistory {
	h := &callHistory{scope: scope, limits: limits, events: make(chan callEvent, limits.queue), stop: make(chan struct{}), done: make(chan struct{})}
	db, err := sql.Open("sqlite", path)
	if err == nil {
		// Single connection keeps page limits and snapshot transactions consistent.
		// This pool is never touched by dispatch, recovery or the operations journal.
		db.SetMaxOpenConns(1)
		_, err = db.Exec(historySchema)
	}
	now := time.Now().UnixNano()
	var gap int64
	if err == nil {
		_, err = db.Exec(fmt.Sprintf("PRAGMA max_page_count=%d", limits.pages))
	}
	if err == nil {
		_, err = db.Exec("INSERT OR IGNORE INTO coverage(id,since) VALUES(1,?)", now)
	}
	if err == nil {
		_, err = db.Exec("UPDATE coverage SET gap=CASE WHEN dirty>0 THEN dirty ELSE gap END, dirty=?,version=?", now, uuid.NewString())
	}
	if err == nil {
		err = db.QueryRow("SELECT gap FROM coverage").Scan(&gap)
	}
	if err == nil {
		// Never infer success or replay a call after a crash.
		_, err = db.Exec(`UPDATE calls SET outcome='unknown',record=json_set(CAST(record AS TEXT),'$.Outcome','unknown','$.Reason','interrupted') WHERE outcome='active'`)
	}
	if err != nil {
		if db != nil {
			db.Close()
		}
		h.markGap()
		close(h.done)
		return h
	}
	h.db = db
	h.gap.Store(gap)
	h.flush(nil)
	go h.run()
	return h
}
func (h *callHistory) markGap() { h.gap.Store(time.Now().UnixNano()) }
func (h *callHistory) gapTime() any {
	if n := h.gap.Load(); n > 0 {
		return time.Unix(0, n).UTC()
	}
	return nil
}
func (h *callHistory) enqueue(e callEvent) {
	if h.db == nil || e.Stage == "" && e.Tool == "" {
		return
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	e.At = e.At.UTC()
	if e.sourceKey == "" {
		e.sourceKey = h.allowed()[e.Channel].storageKey(e.Channel)
	}
	select {
	case h.events <- e:
	default:
		h.markGap()
	}
}
func (h *callHistory) close() {
	close(h.stop)
	<-h.done
	if h.db != nil {
		h.db.Close()
	}
}
func (h *callHistory) run() {
	defer close(h.done)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case e := <-h.events:
			batch := []callEvent{e}
			for len(batch) < 128 && len(h.events) > 0 {
				batch = append(batch, <-h.events)
			}
			h.flush(batch)
		case <-ticker.C:
			h.flush(nil)
		case <-h.stop:
			for len(h.events) > 0 {
				var batch []callEvent
				for len(batch) < 128 && len(h.events) > 0 {
					batch = append(batch, <-h.events)
				}
				h.flush(batch)
			}
			h.db.Exec("UPDATE coverage SET dirty=0,gap=?", h.gap.Load())
			return
		}
	}
}

func (h *callHistory) flush(batch []callEvent) {
	if err := h.write(batch); err != nil {
		h.markGap()
		// Free space independently of the failed transaction, then retry once.
		var sqliteErr interface{ Code() int }
		if errors.As(err, &sqliteErr) && sqliteErr.Code()&255 == 13 && h.prune(true) == nil {
			_ = h.write(batch)
		}
	}
	if err := h.prune(false); err != nil {
		h.markGap()
	}
}

// A public channel name can be reused by another profile on the same port.
// Keep it in the display record, but scope every SQL lookup to the binding.
func (c channelInfo) storageKey(name string) string {
	if c.historyKey != "" {
		return c.historyKey
	}
	return name
}

func (h *callHistory) write(batch []callEvent) error {
	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	changed := false
	for _, e := range batch {
		info, ok := h.allowed()[e.Channel]
		if !ok || info.obsolete {
			continue
		}
		key := info.storageKey(e.Channel)
		if e.sourceKey != "" && e.sourceKey != key {
			if e.sourceKey != info.linkedKey {
				continue
			}
			key = e.sourceKey
		}
		var r callRecord
		if e.Stage == "started" {
			if e.sourceConnection != "" {
				info.Connection = e.sourceConnection
			}
			r = callRecord{ID: e.ID, Channel: e.Channel, Transport: e.Transport, Info: info, Start: e.At, Times: map[string]time.Time{}, Outcome: "active"}
		} else {
			var raw []byte
			if e.ID != "" {
				err = tx.QueryRow("SELECT record FROM calls WHERE id=? AND channel=?", e.ID, key).Scan(&raw)
			} else {
				err = tx.QueryRow("SELECT record FROM calls WHERE channel=? AND job=? AND session=?", key, e.Job, e.Session).Scan(&raw)
			}
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if err = json.Unmarshal(raw, &r); err != nil {
				return err
			}
			if _, seen := r.Times[e.Stage]; seen {
				continue
			}
		}
		r.apply(e)
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO calls(id,started,channel,project,tool,outcome,duration,job,session,operation,record)
    VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET tool=excluded.tool,outcome=excluded.outcome,
    duration=excluded.duration,job=excluded.job,session=excluded.session,operation=excluded.operation,record=excluded.record
    WHERE calls.channel=excluded.channel`,
			r.ID, r.Start.UnixNano(), key, r.Info.Project, r.Tool, r.Outcome, r.Duration, r.Job, r.Session, r.Operation, raw)
		if err != nil {
			return err
		}
		changed = true
	}
	if changed || len(batch) == 0 {
		if _, err = tx.Exec("UPDATE coverage SET version=CASE WHEN ? OR gap<>? THEN ? ELSE version END,gap=?", changed, h.gap.Load(), uuid.NewString(), h.gap.Load()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (h *callHistory) prune(pressure bool) error {
	for {
		var count, pages, free int
		if err := h.db.QueryRow("SELECT (SELECT count(*) FROM calls),page_count,freelist_count FROM pragma_page_count,pragma_freelist_count").Scan(&count, &pages, &free); err != nil {
			return err
		}
		extra := count - h.limits.count
		if pages-free >= h.limits.pages*95/100 || pressure {
			extra = max(extra, 128)
		}
		cutoff := time.Now().Add(-h.limits.age).UnixNano()
		var oldest sql.NullInt64
		if err := h.db.QueryRow("SELECT min(started) FROM calls WHERE outcome!='active'").Scan(&oldest); err != nil {
			return err
		}
		if !oldest.Valid {
			if extra > 0 {
				h.markGap()
			}
			return nil
		}
		if extra <= 0 && oldest.Int64 >= cutoff {
			return nil
		}
		tx, err := h.db.Begin()
		if err != nil {
			return err
		}
		n := 128
		if extra > 0 {
			n = min(extra, n)
			cutoff = 1<<63 - 1
		}
		_, err = tx.Exec(`DELETE FROM calls WHERE id IN (SELECT id FROM calls WHERE outcome!='active' AND started<? ORDER BY started,id LIMIT ?)`, cutoff, n)
		if err == nil {
			_, err = tx.Exec("UPDATE coverage SET version=?,since=coalesce((SELECT min(started) FROM calls),?),gap=?", uuid.NewString(), time.Now().UnixNano(), h.gap.Load())
		}
		if err != nil {
			tx.Rollback()
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		if pressure {
			return nil
		}
	}
}

func (h *callHistory) last(name string) any {
	if h.db == nil {
		return nil
	}
	info, ok := h.allowed()[name]
	if !ok {
		return nil
	}
	var id, tool, outcome string
	var start int64
	err := h.db.QueryRow("SELECT id,tool,outcome,started FROM calls WHERE channel IN (?,?) ORDER BY started DESC,id DESC LIMIT 1", info.storageKey(name), info.linkedKey).Scan(&id, &tool, &outcome, &start)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			h.markGap()
		}
		return nil
	}
	return object{"ID": id, "Tool": tool, "Outcome": outcome, "Start": time.Unix(0, start).UTC()}
}
