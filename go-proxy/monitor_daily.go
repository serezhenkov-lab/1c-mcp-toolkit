package main

import (
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// The daily rows and the journal share a transaction, not a retention window.
// IDs must never be reused: a surviving card can outlive its aggregate.
const dailySchema = `
CREATE TABLE IF NOT EXISTS daily_meta(
 id INTEGER PRIMARY KEY CHECK(id=1), since INTEGER NOT NULL,
 gap INTEGER NOT NULL DEFAULT 0, reason TEXT NOT NULL DEFAULT '', last_version TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS daily(
 id INTEGER PRIMARY KEY AUTOINCREMENT, day INTEGER NOT NULL,
 channel TEXT NOT NULL, project TEXT NOT NULL, tool TEXT NOT NULL,
 mode TEXT NOT NULL, proxy TEXT NOT NULL, build TEXT NOT NULL, epf TEXT NOT NULL,
 outcome TEXT NOT NULL, n INTEGER NOT NULL CHECK(n>=0),
 measured INTEGER NOT NULL CHECK(measured BETWEEN 0 AND n), ms INTEGER NOT NULL CHECK(ms>=0),
 UNIQUE(day,channel,project,tool,mode,proxy,build,epf,outcome));
CREATE INDEX IF NOT EXISTS by_daily_id ON calls(daily_id) WHERE daily_id IS NOT NULL;
CREATE TABLE IF NOT EXISTS daily_late(
 id TEXT PRIMARY KEY, started INTEGER NOT NULL, channel TEXT NOT NULL,
 job TEXT NOT NULL, session TEXT NOT NULL, daily_id INTEGER NOT NULL,
 duration INTEGER, waiting INTEGER NOT NULL, received INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS late_job ON daily_late(channel,job,session) WHERE job<>'';
CREATE INDEX IF NOT EXISTS late_expiry ON daily_late(started);
CREATE INDEX IF NOT EXISTS late_priority ON daily_late(waiting,started);
-- Keep only the fields needed to identify a retry or amend an unresolved
-- contribution. Never copy a card body, arguments, result or credentials.
CREATE TEMP TRIGGER IF NOT EXISTS daily_retire AFTER DELETE ON main.calls
 WHEN OLD.daily_id IS NOT NULL
 BEGIN
  INSERT OR IGNORE INTO daily_late(id,started,channel,job,session,daily_id,duration,waiting,received)
  VALUES(OLD.id,OLD.started,OLD.channel,coalesce(OLD.job,''),coalesce(OLD.session,''),OLD.daily_id,
    OLD.duration,CASE WHEN coalesce(OLD.operation,'')<>'' THEN -1 ELSE OLD.outcome='unknown' END,
    coalesce(json_extract(CAST(OLD.record AS TEXT),'$.Receipt'),'')<>'');
 END;
`

func initDaily(db *sql.DB, now int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var column int
	if err = tx.QueryRow("SELECT count(*) FROM pragma_table_info('calls') WHERE name='daily_id'").Scan(&column); err != nil {
		return err
	}
	if column == 0 {
		// NULL is permanent for pre-migration cards. No retroactive counts.
		if _, err = tx.Exec("ALTER TABLE calls ADD COLUMN daily_id INTEGER"); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(dailySchema + valueSchema); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT OR IGNORE INTO value_meta(id,since) VALUES(1,?)", now); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT OR IGNORE INTO daily_meta(id,since,last_version) SELECT 1,?,version FROM coverage WHERE id=1", now); err != nil {
		return err
	}
	// Older executables update coverage on every open, but don't keep
	// daily totals. Detect a clean downgrade as well as a crashed writer.
	if _, err = tx.Exec(`UPDATE daily_meta SET gap=?,reason=CASE WHEN dirty>0 THEN 'interrupted' ELSE 'collection_paused' END
		FROM coverage WHERE coverage.id=1 AND daily_meta.since<? AND (dirty>0 OR last_version<>version)`, now, now); err != nil {
		return err
	}
	// Finish in-flight contributions once, in the same commit as their
	// cards. No attempt to execute a command is made during startup.
	if _, err = tx.Exec(`
	INSERT INTO daily(day,channel,project,tool,mode,proxy,build,epf,outcome,n,measured,ms)
	 SELECT day,channel,project,tool,mode,proxy,build,epf,'unknown',n,0,0 FROM daily WHERE outcome='active'
	 ON CONFLICT(day,channel,project,tool,mode,proxy,build,epf,outcome) DO UPDATE SET n=n+excluded.n;
	UPDATE calls SET daily_id=(SELECT b.id FROM daily a JOIN daily b USING(day,channel,project,tool,mode,proxy,build,epf)
	  WHERE a.id=calls.daily_id AND b.outcome='unknown')
	  WHERE daily_id IN (SELECT id FROM daily WHERE outcome='active');
	DELETE FROM daily WHERE outcome='active';
	UPDATE calls SET outcome='unknown',record=json_set(CAST(record AS TEXT),'$.Outcome','unknown','$.Reason','interrupted') WHERE outcome='active';`); err != nil {
		return err
	}
	return tx.Commit()
}

func (h *callHistory) closeCoverage() error {
	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("UPDATE daily_meta SET last_version=(SELECT version FROM coverage WHERE id=1)"); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE coverage SET dirty=0,gap=?", h.gap.Load()); err != nil {
		return err
	}
	return tx.Commit()
}

func dailyGap(tx *sql.Tx, reason string) error {
	_, err := tx.Exec("UPDATE daily_meta SET gap=?,reason=? WHERE id=1", time.Now().UnixNano(), reason)
	return err
}

type dailyGroup struct {
	day                                             int64
	channel, project, tool, mode, proxy, build, epf string
}

func (g dailyGroup) include(tx *sql.Tx, state string, duration *int64) (int64, error) {
	n, ms := dailyMeasurement(state, duration)
	var id int64
	err := tx.QueryRow(`INSERT INTO daily(day,channel,project,tool,mode,proxy,build,epf,outcome,n,measured,ms)
		VALUES(?,?,?,?,?,?,?,?,?,1,?,?)
		ON CONFLICT(day,channel,project,tool,mode,proxy,build,epf,outcome)
		DO UPDATE SET n=n+1,measured=measured+excluded.measured,ms=ms+excluded.ms RETURNING id`,
		g.day, g.channel, g.project, g.tool, g.mode, g.proxy, g.build, g.epf, state, n, ms).Scan(&id)
	return id, err
}

func dailyMeasurement(state string, duration *int64) (int, int64) {
	if duration != nil && (state == "success" || state == "error") {
		return 1, *duration
	}
	return 0, 0
}

func beginDaily(tx *sql.Tx, key string, r *callRecord) (int64, error) {
	g := dailyGroup{day: r.Start.UTC().Truncate(24 * time.Hour).UnixNano(), channel: key, project: r.Info.Project, tool: r.Tool}
	at := r.Start.UnixNano()
	err := tx.QueryRow(`SELECT mode,version,build,epf FROM tool_intervals WHERE channel=? AND project=?
		AND started<=? AND (ended IS NULL OR ended>?) ORDER BY started DESC,id DESC LIMIT 1`,
		key, r.Info.Project, at, at).Scan(&g.mode, &g.proxy, &g.build, &g.epf)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return g.include(tx, r.Outcome, r.Duration)
}

// Move just one contribution. The original group supplies the day and all
// dimensions even if the tool, channel label or executable has changed since.
func moveDaily(tx *sql.Tx, id int64, oldDuration *int64, state string, duration *int64) (int64, error) {
	var g dailyGroup
	var old string
	err := tx.QueryRow("SELECT day,channel,project,tool,mode,proxy,build,epf,outcome FROM daily WHERE id=?", id).
		Scan(&g.day, &g.channel, &g.project, &g.tool, &g.mode, &g.proxy, &g.build, &g.epf, &old)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, ms := dailyMeasurement(old, oldDuration)
	if _, err = tx.Exec("UPDATE daily SET n=n-1,measured=measured-?,ms=ms-? WHERE id=?", n, ms, id); err != nil {
		return 0, err
	}
	next, err := g.include(tx, state, duration)
	if err == nil {
		_, err = tx.Exec("DELETE FROM daily WHERE id=? AND n=0", id)
	}
	return next, err
}

// Match only within the original binding. Job alone is not unique, and
// operation IDs are also present on status reads and idempotent retries.
func resolveHistoryID(tx *sql.Tx, key string, e callEvent) (string, bool, error) {
	if e.ID != "" {
		return e.ID, false, nil
	}
	if e.Job == "" {
		return "", false, nil
	}
	rows, err := tx.Query(`SELECT id FROM calls WHERE channel=? AND job=? AND session=?
		UNION ALL SELECT id FROM daily_late WHERE channel=? AND job<>'' AND job=? AND session=? LIMIT 2`,
		key, e.Job, e.Session, key, e.Job, e.Session)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	var id string
	for rows.Next() {
		if id != "" {
			return "", true, nil
		}
		if err = rows.Scan(&id); err != nil {
			return "", false, err
		}
	}
	return id, false, rows.Err()
}

func (h *callHistory) amendRetired(tx *sql.Tx, key, id string, e callEvent) (bool, error) {
	if e.Receipt == "" {
		return false, nil
	}
	var started, bucket int64
	var duration *int64
	var waiting int
	var received bool
	err := tx.QueryRow(`SELECT started,daily_id,duration,waiting,received FROM daily_late WHERE id=? AND channel=?`, id, key).
		Scan(&started, &bucket, &duration, &waiting, &received)
	if errors.Is(err, sql.ErrNoRows) {
		return true, dailyGap(tx, "late_unmatched")
	}
	if err != nil {
		return false, err
	}
	// An operation may first become identifiable after a restart. Its
	// receipt cannot amend MCP, so it no longer needs a pending slot.
	if waiting == 1 && e.Operation != "" {
		_, err = tx.Exec("UPDATE daily_late SET waiting=-1,received=1 WHERE id=?", id)
		return false, err
	}
	if waiting < 0 || e.Operation != "" || (e.Stage != "conflict" && (received || waiting == 0)) {
		return false, nil
	}
	if e.At.UnixNano() < started || e.At.UnixNano()-started >= int64(h.dailyLimits().lateAge) {
		return true, dailyGap(tx, "late_expired")
	}
	if e.Stage == "conflict" && waiting == 1 {
		return false, nil
	}
	next, err := moveDaily(tx, bucket, duration, e.Receipt, duration)
	if err != nil {
		return false, err
	}
	if next == 0 {
		return true, dailyGap(tx, "late_expired")
	}
	// Keep the resolved key for duplicate suppression. A conflict is final.
	flag := 0
	if e.Stage == "conflict" {
		flag = -1
	}
	_, err = tx.Exec("UPDATE daily_late SET daily_id=?,waiting=?,received=1 WHERE id=?", next, flag, id)
	return true, err
}

type dailyLimits struct {
	days, groups, links int
	lateAge             time.Duration
}

var defaultDailyLimits = dailyLimits{days: 730, groups: 100000, links: 20000, lateAge: 30 * 24 * time.Hour}

func (h *callHistory) dailyLimits() dailyLimits {
	if h.limits.daily.groups == 0 {
		return defaultDailyLimits
	}
	return h.limits.daily
}

// Drop the oldest groups first. Deleting a group never resurrects calls or
// invalidates the remaining journal cards. An evicted group ID stays retired.
func (h *callHistory) trimDaily(tx *sql.Tx, now time.Time, maintenance bool) (bool, error) {
	limits := h.dailyLimits()
	var reason string
	var late bool
	if maintenance {
		floor := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, 1-limits.days).UnixNano()
		res, err := tx.Exec("DELETE FROM daily WHERE day<?", floor)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			if _, err = tx.Exec("UPDATE daily_meta SET since=max(since,?)", floor); err != nil {
				return false, err
			}
			reason = "daily_age"
		}
		late, err = h.trimLate(tx, now)
		if err != nil {
			return false, err
		}
		if late {
			reason = ""
		}
	}
	var extra int
	if err := tx.QueryRow("SELECT count(*)-? FROM daily", limits.groups).Scan(&extra); err != nil {
		return false, err
	}
	if extra > 0 {
		if _, err := tx.Exec("DELETE FROM daily WHERE id IN (SELECT id FROM daily ORDER BY day,id LIMIT ?)", extra); err != nil {
			return false, err
		}
		reason = "daily_limit"
	}
	if reason != "" {
		return true, dailyGap(tx, reason)
	}
	return late, nil
}

func (h *callHistory) trimLate(tx *sql.Tx, now time.Time) (bool, error) {
	limits := h.dailyLimits()
	cutoff := now.Add(-limits.lateAge).UnixNano()
	var expired bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM daily_late WHERE started<=? AND waiting=1)", cutoff).Scan(&expired); err != nil {
		return false, err
	}
	if _, err := tx.Exec("DELETE FROM daily_late WHERE started<=?", cutoff); err != nil {
		return false, err
	}
	// Completed entries are only replay guards. Discard them before
	// unresolved links so they cannot displace a pending correction.
	var extra, pending int
	if err := tx.QueryRow("SELECT count(*)-?,(SELECT count(*) FROM daily_late WHERE waiting=1) FROM daily_late", limits.links).Scan(&extra, &pending); err != nil {
		return false, err
	}
	if extra > 0 {
		if _, err := tx.Exec("DELETE FROM daily_late WHERE id IN (SELECT id FROM daily_late ORDER BY waiting,started LIMIT ?)", extra); err != nil {
			return false, err
		}
	}
	if pending > limits.links {
		return true, dailyGap(tx, "late_limit")
	}
	if expired {
		return true, dailyGap(tx, "late_expired")
	}
	return false, nil
}

// An exhausted shared page budget is different from ordinary card expiry.
// Discard completed replay guards first. Only when normal history pruning
// cannot free space may the writer evict pending corrections or aggregates.
func (h *callHistory) freeDailySpace(lastResort bool) (bool, error) {
	tx, err := h.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	cut, err := tx.Exec(`DELETE FROM daily_late WHERE id IN
  (SELECT id FROM daily_late WHERE waiting<=0 ORDER BY waiting,started LIMIT 128)`)
	if err != nil {
		return false, err
	}
	if n, _ := cut.RowsAffected(); n > 0 {
		return true, tx.Commit()
	}
	if !lastResort {
		freed, err := trimValue(tx, time.Now(), false, true)
		if !freed || err != nil {
			return false, err
		}
		return true, tx.Commit()
	}
	cut, err = tx.Exec("DELETE FROM daily_late WHERE id IN (SELECT id FROM daily_late ORDER BY started LIMIT 128)")
	if err != nil {
		return false, err
	}
	if n, _ := cut.RowsAffected(); n == 0 {
		cut, err = tx.Exec("DELETE FROM daily WHERE id IN (SELECT id FROM daily WHERE outcome!='active' ORDER BY day,id LIMIT 128)")
		if err != nil {
			return false, err
		}
		if n, _ = cut.RowsAffected(); n == 0 {
			return false, nil
		}
	}
	if err = dailyGap(tx, "storage_pressure"); err != nil {
		return false, err
	}
	if _, err = tx.Exec("UPDATE coverage SET version=?", uuid.NewString()); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
