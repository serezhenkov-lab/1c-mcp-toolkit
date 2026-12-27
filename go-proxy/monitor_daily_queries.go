package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Registration can change without a database write. Include visible channel
// names and both binding roles in the snapshot, keeping storage keys private.
func dailyReportVersion(version string, scope map[string]channelInfo) string {
	bindings := make(map[string][2]string, len(scope))
	for name, info := range scope {
		if !info.obsolete {
			bindings[name] = [2]string{info.storageKey(name), info.linkedKey}
		}
	}
	// encoding/json sorts string map keys independently of iteration order.
	data, _ := json.Marshal([]any{version, bindings})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// The long report and its drill-down share the snapshot, the current
// authorization scope (including verified links) and the UTC day window.
func (h *callHistory) readDaily(tx *sql.Tx, path string, q url.Values, names map[string]string, version string) (object, int) {
	args := make([]any, 0, len(names))
	channel := q.Get("channel")
	for key, visible := range names {
		if channel == "" || channel == visible {
			args = append(args, key)
		}
	}
	if channel != "" && len(args) == 0 {
		return nil, 404
	}
	if q.Get("operation") != "" {
		// Operations are not a dimension of the daily aggregates.
		return nil, 400
	}
	where := " WHERE d.n>0 AND d.channel IN (" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")"
	for _, key := range []string{"project", "tool", "outcome", "mode", "proxy", "build", "epf"} {
		if value := q.Get(key); value != "" {
			if value == "~" {
				value = ""
			}
			where += " AND d." + key + "=?"
			args = append(args, value)
		}
	}
	// Pre-migration calls and cards whose daily groups expired are
	// available only in the original journal. Never infer their dimensions.
	match := "calls.daily_id=d.id AND calls.channel=d.channel"
	measuredOnly := q.Get("measured") == "1"
	if measuredOnly {
		where += " AND d.measured>0 AND d.outcome IN ('success','error')"
		match += " AND calls.duration IS NOT NULL"
	}

	var since, gap int64
	var reason string
	if tx.QueryRow("SELECT since,gap,reason FROM daily_meta WHERE id=1").Scan(&since, &gap, &reason) != nil {
		return nil, 503
	}
	if lost := h.gap.Load(); lost > gap {
		gap, reason = lost, "history_gap"
	}
	sinceTime := time.Unix(0, since).UTC()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	from, to := sinceTime.Truncate(24*time.Hour), today.AddDate(0, 0, 1)
	if q.Get("from") == "" {
		var first sql.NullInt64
		if tx.QueryRow("SELECT min(d.day) FROM daily d"+where, args...).Scan(&first) != nil {
			return nil, 503
		}
		if first.Valid && first.Int64 < from.UnixNano() {
			from = time.Unix(0, first.Int64).UTC()
		}
	}
	for _, key := range []string{"from", "to"} {
		if v := q.Get(key); v != "" {
			stamp, err := time.Parse(time.RFC3339Nano, v)
			_, offset := stamp.Zone()
			if err != nil || stamp.Year() < 1970 || stamp.Year() > 2261 || offset != 0 || !stamp.Equal(stamp.Truncate(24*time.Hour)) {
				return nil, 400
			}
			if key == "from" {
				from = stamp.UTC()
			} else {
				to = stamp.UTC()
			}
		}
	}
	if !from.Before(to) {
		if q.Get("from") != "" || to.UnixNano() == 0 {
			return nil, 400
		}
		from = to.AddDate(0, 0, -1)
	}
	where += " AND d.day>=? AND d.day<?"
	args = append(args, from.UnixNano(), to.UnixNano())
	var gapTime any
	if gap > 0 {
		gapTime = time.Unix(0, gap).UTC()
	}
	if gap == 0 || gap < from.UnixNano() {
		reason = ""
	} else if reason == "" {
		reason = "history_gap"
	}
	if from.Before(sinceTime) && reason == "" {
		reason = "before_collection"
	}
	res := object{
		"daily": true, "version": version, "from": from, "to": to, "since": sinceTime,
		"gap": gapTime, "partial": reason != "", "reason": reason,
		"incomplete_day": !from.After(today) && to.After(today),
	}
	if path == "/ui/log" {
		result, status := readCallPage(tx, q, res, " FROM daily d JOIN calls ON "+match+where, args)
		if status == 200 {
			result["saved"] = result["count"]
		}
		return result, status
	}

	// An indexed count, not a join over individual calls: each daily
	// contribution must count exactly once regardless of the remaining cards.
	rows, err := tx.Query(`SELECT d.day,d.channel,d.project,d.tool,d.outcome,d.mode,d.proxy,d.build,d.epf,
		d.n,d.measured,d.ms,(SELECT count(*) FROM calls WHERE `+match+`) FROM daily d`+where, args...)
	if err != nil {
		return nil, 503
	}
	defer rows.Close()

	keys := [...]string{"day", "channel", "project", "tool", "outcome", "mode", "proxy", "build", "epf"}
	groups := make(map[string]map[string]*totals, len(keys))
	savedGroups := make(map[string]map[string]int, len(keys))
	for _, key := range keys {
		groups[key] = map[string]*totals{}
		savedGroups[key] = map[string]int{}
	}
	var all totals
	var saved int
	for rows.Next() {
		var day, milliseconds int64
		var n, measured, remaining int
		var channel, project, tool, state, mode, proxy, build, epf string
		if rows.Scan(&day, &channel, &project, &tool, &state, &mode, &proxy, &build, &epf, &n, &measured, &milliseconds, &remaining) != nil {
			return nil, 503
		}
		if measuredOnly {
			n = measured
		}
		all.addCounts(state, n, measured, milliseconds)
		saved += remaining
		values := [...]string{time.Unix(0, day).UTC().Format(time.DateOnly), names[channel], project, tool, state, mode, proxy, build, epf}
		for i, key := range keys {
			value := values[i]
			if value == "" {
				value = "~"
			}
			if groups[key][value] == nil {
				groups[key][value] = &totals{}
			}
			groups[key][value].addCounts(state, n, measured, milliseconds)
			savedGroups[key][value] += remaining
		}
	}
	if rows.Err() != nil {
		return nil, 503
	}
	res["totals"], res["groups"] = all, groups
	res["saved"], res["saved_groups"] = saved, savedGroups
	return res, 200
}
