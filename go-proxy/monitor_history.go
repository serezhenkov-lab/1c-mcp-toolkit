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
	daily               dailyLimits
}

var defaultLimits = historyLimits{age: 30 * 24 * time.Hour, count: 100000, pages: 32768, queue: 4096, daily: defaultDailyLimits}

type callHistory struct {
	localDebug atomic.Bool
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
CREATE TABLE IF NOT EXISTS tool_intervals (
 id INTEGER PRIMARY KEY, channel TEXT NOT NULL, project TEXT NOT NULL,
 started INTEGER NOT NULL, ended INTEGER, observed INTEGER NOT NULL,
 mode TEXT NOT NULL, version TEXT NOT NULL, build TEXT NOT NULL, epf TEXT NOT NULL,
 names TEXT NOT NULL, ready INTEGER, listed INTEGER);
CREATE UNIQUE INDEX IF NOT EXISTS current_catalog ON tool_intervals(channel) WHERE ended IS NULL;
CREATE INDEX IF NOT EXISTS catalog_end ON tool_intervals(ended);
-- An unclean shutdown offers no evidence after the last sample.
UPDATE tool_intervals SET ended=observed+1 WHERE ended IS NULL;
CREATE TABLE IF NOT EXISTS channel_actions (
 id INTEGER PRIMARY KEY, started INTEGER NOT NULL, channel TEXT NOT NULL,
 action TEXT NOT NULL, forms INTEGER NOT NULL, queued INTEGER NOT NULL,
 awaiting INTEGER NOT NULL, outcome TEXT NOT NULL);
UPDATE channel_actions SET outcome='unknown' WHERE outcome IN ('pending','waiting_form');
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
		err = initDaily(db, now)
	}
	if err == nil {
		_, err = db.Exec("UPDATE coverage SET gap=CASE WHEN dirty>0 THEN dirty ELSE gap END, dirty=?,version=?", now, uuid.NewString())
	}
	if err == nil {
		err = db.QueryRow("SELECT gap FROM coverage").Scan(&gap)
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
func (h *callHistory) enqueue(e callEvent) bool {
	if h.db == nil || e.Stage == "" && e.Tool == "" {
		return false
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
		return true
	default:
		h.markGap()
		return false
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
			if _, err := h.db.Exec("UPDATE tool_intervals SET ended=max(observed+1,?) WHERE ended IS NULL", time.Now().UnixNano()); err != nil {
				h.markGap()
			}
			if err := h.closeCoverage(); err != nil {
				h.markGap()
			}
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
	linked := false
	for _, e := range batch {
		info, ok := h.historySource(e.Channel)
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
		if e.catalog != nil {
			// Listing tools and passive readiness samples must not break
			// pagination of an unchanged set of calls.
			if err := writeCatalog(tx, key, info, e); err != nil {
				return err
			}
			continue
		}
		var r callRecord
		var bucket sql.NullInt64
		if e.Stage == "started" {
			var duplicate bool
			if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM calls WHERE id=? UNION ALL SELECT 1 FROM daily_late WHERE id=?)", e.ID, e.ID).Scan(&duplicate); err != nil {
				return err
			}
			if duplicate {
				continue
			}
			if e.sourceConnection != "" {
				info.Connection = e.sourceConnection
			}
			r = callRecord{ID: e.ID, Channel: e.Channel, Transport: e.Transport, Info: info, Start: e.At, Times: map[string]time.Time{}, Outcome: "active"}
		} else {
			var raw []byte
			id, ambiguous, err := resolveHistoryID(tx, key, e)
			if err != nil {
				return err
			}
			if ambiguous {
				if err = dailyGap(tx, "late_ambiguous"); err != nil {
					return err
				}
				changed = true
				continue
			}
			err = tx.QueryRow("SELECT record,daily_id FROM calls WHERE id=? AND channel=?", id, key).Scan(&raw, &bucket)
			if errors.Is(err, sql.ErrNoRows) {
				updated, err := h.amendRetired(tx, key, id, e)
				if err != nil {
					return err
				}
				changed = changed || updated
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
		before, duration := r.Outcome, r.Duration
		if e.Receipt != "" && bucket.Valid && (e.At.Before(r.Start) || e.At.Sub(r.Start) >= h.dailyLimits().lateAge) {
			if err = dailyGap(tx, "late_expired"); err != nil {
				return err
			}
			changed = true
			continue
		}
		r.apply(e)
		if e.Stage == "started" {
			bucket.Int64, err = beginDaily(tx, key, &r)
			bucket.Valid = bucket.Int64 != 0
			if err == nil && e.taskHash != "" {
				_, err = tx.Exec("INSERT INTO value_calls(call_id,task,daily_id) VALUES(?,?,?)", r.ID, e.taskHash, bucket)
				linked = true
			}
		} else if bucket.Valid && (before != r.Outcome || duration != r.Duration) {
			bucket.Int64, err = moveDaily(tx, bucket.Int64, duration, r.Outcome, r.Duration)
			bucket.Valid = bucket.Int64 != 0
		}
		if err != nil {
			return err
		}
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO calls(id,started,channel,project,tool,outcome,duration,job,session,operation,record,daily_id)
    VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET tool=excluded.tool,outcome=excluded.outcome,daily_id=excluded.daily_id,
    duration=excluded.duration,job=excluded.job,session=excluded.session,operation=excluded.operation,record=excluded.record
    WHERE calls.channel=excluded.channel`,
			r.ID, r.Start.UnixNano(), key, r.Info.Project, r.Tool, r.Outcome, r.Duration, r.Job, r.Session, r.Operation, raw, bucket)
		if err != nil {
			return err
		}
		changed = true
	}
	if len(batch) == 0 {
		if _, err := tx.Exec("DELETE FROM tool_intervals WHERE ended<=?", time.Now().Add(-h.limits.age).UnixNano()); err != nil {
			return err
		}
	}
	if changed || len(batch) == 0 {
		trimmed, err := h.trimDaily(tx, time.Now(), len(batch) == 0)
		if err != nil {
			return err
		}
		changed = changed || trimmed
		if linked || len(batch) == 0 {
			if _, err = trimValue(tx, time.Now(), len(batch) == 0, false); err != nil {
				return err
			}
		}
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
		lowSpace := pages-free >= h.limits.pages*95/100 || pressure
		if lowSpace {
			// Evict closed intervals before sacrificing execution history.
			cut, err := h.db.Exec("DELETE FROM tool_intervals WHERE id IN (SELECT id FROM tool_intervals WHERE ended IS NOT NULL ORDER BY ended LIMIT 128)")
			if err != nil {
				return err
			}
			if n, _ := cut.RowsAffected(); n > 0 {
				h.markGap()
				if _, err = h.db.Exec("UPDATE coverage SET version=?,gap=?", uuid.NewString(), h.gap.Load()); err != nil {
					return err
				}
				if pressure {
					return nil
				}
				continue
			}
			freed, err := h.freeDailySpace(false)
			if err != nil {
				return err
			}
			if freed {
				if pressure {
					return nil
				}
				continue
			}
			extra = max(extra, 128)
		}
		cutoff := time.Now().Add(-h.limits.age).UnixNano()
		var oldest sql.NullInt64
		if err := h.db.QueryRow("SELECT min(started) FROM calls WHERE outcome!='active'").Scan(&oldest); err != nil {
			return err
		}
		if !oldest.Valid {
			if lowSpace {
				freed, err := h.freeDailySpace(true)
				if err != nil {
					return err
				}
				if freed {
					if pressure {
						return nil
					}
					continue
				}
			}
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
			_, err = h.trimLate(tx, time.Now())
		}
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
