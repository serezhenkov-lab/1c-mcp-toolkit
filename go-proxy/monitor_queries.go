package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type totals struct {
	Count, Success, Errors, Active, Unknown, Denied, Cancelled, Measured int
	Milliseconds                                                         int64
}

func (s *totals) add(state string, ms sql.NullInt64) {
	s.Count++
	switch state {
	case "success":
		s.Success++
	case "error":
		s.Errors++
	case "active":
		s.Active++
	case "unknown":
		s.Unknown++
	case "denied":
		s.Denied++
	case "cancelled":
		s.Cancelled++
	}
	if ms.Valid && (state == "success" || state == "error") {
		s.Measured++
		s.Milliseconds += ms.Int64
	}
}
func (s totals) MarshalJSON() ([]byte, error) {
	type plain totals
	var avg, rate *float64
	if s.Measured > 0 {
		v := float64(s.Milliseconds) / float64(s.Measured)
		avg = &v
	}
	if n := s.Success + s.Errors; n > 0 {
		v := float64(s.Errors) / float64(n)
		rate = &v
	}
	return json.Marshal(struct {
		plain
		Average, Rate *float64
	}{plain(s), avg, rate})
}

func (h *callHistory) read(ctx context.Context, path string, q url.Values) (object, int) {
	if h.db == nil {
		return nil, 503
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 503
	}
	defer tx.Rollback()
	scope := h.allowed()
	names := make(map[string]string, len(scope))
	for name, info := range scope {
		if info.obsolete {
			continue
		}
		names[info.storageKey(name)] = name
		if info.linkedKey != "" {
			names[info.linkedKey] = name
		}
	}
	if path == "/ui/call" {
		var raw []byte
		var channel string
		err = tx.QueryRow("SELECT channel,record FROM calls WHERE id=?", q.Get("id")).Scan(&channel, &raw)
		name, ok := names[channel]
		if err != nil || !ok || q.Get("channel") != "" && q.Get("channel") != name {
			return nil, 404
		}
		info := scope[name]
		var r callRecord
		if json.Unmarshal(raw, &r) != nil {
			return nil, 503
		}
		r.expire(time.Now())
		if !info.Details {
			r.Limit = nil
			r.Rows = nil
		}
		related := []string{}
		if r.Operation != "" {
			rows, e := tx.Query("SELECT id FROM calls WHERE channel IN (?,?) AND operation=? AND id<>? ORDER BY started DESC,id DESC LIMIT 20", info.storageKey(name), info.linkedKey, r.Operation, r.ID)
			if e != nil {
				return nil, 503
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if rows.Scan(&id) != nil {
					return nil, 503
				}
				related = append(related, id)
			}
			if rows.Err() != nil {
				return nil, 503
			}
		}
		return object{"call": r, "details": info.Details && r.Info.Details, "related": related, "gap": h.gapTime()}, 200
	}
	if path != "/ui/log" && path != "/ui/stats" {
		return nil, 404
	}
	var since int64
	var version string
	if tx.QueryRow("SELECT since,version FROM coverage").Scan(&since, &version) != nil {
		return nil, 503
	}
	if v := q.Get("version"); v != "" && v != version {
		return nil, 409
	}
	args := []any{}
	for channel := range names {
		args = append(args, channel)
	}
	where := " WHERE channel IN (" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")"
	for _, key := range []string{"project", "channel", "tool", "outcome", "operation"} {
		if value := q.Get(key); value != "" {
			if key == "channel" {
				info, ok := scope[value]
				if !ok || info.obsolete {
					return nil, 404
				}
				where += " AND channel IN (?,?)"
				args = append(args, info.storageKey(value), info.linkedKey)
				continue
			}
			if key == "project" && value == "~" {
				value = ""
			}
			where += " AND " + key + "=?"
			args = append(args, value)
		}
	}
	if q.Get("measured") == "1" {
		where += " AND duration IS NOT NULL AND outcome IN ('success','error')"
	}
	partial := false
	for _, key := range []string{"from", "to"} {
		if value := q.Get(key); value != "" {
			stamp, e := time.Parse(time.RFC3339Nano, value)
			if e != nil || stamp.Year() < 1970 || stamp.Year() > 2261 {
				return nil, 400
			}
			if key == "from" {
				partial = stamp.UnixNano() < since
				where += " AND started>=?"
			} else {
				where += " AND started<?"
			}
			args = append(args, stamp.UnixNano())
		}
	}
	res := object{"since": time.Unix(0, since).UTC(), "version": version, "gap": h.gapTime(), "partial": partial}
	if path == "/ui/log" {
		const size = 25
		page := 0
		if q.Get("page") != "" {
			page, err = strconv.Atoi(q.Get("page"))
			if err != nil || page < 0 || page > 100000 {
				return nil, 400
			}
		}
		var count int
		if tx.QueryRow("SELECT count(*) FROM calls"+where, args...).Scan(&count) != nil {
			return nil, 503
		}
		rows, e := tx.Query("SELECT record FROM calls"+where+" ORDER BY started DESC,id DESC LIMIT ? OFFSET ?", append(args, size, page*size)...)
		if e != nil {
			return nil, 503
		}
		defer rows.Close()
		calls := []callRecord{}
		for rows.Next() {
			var raw []byte
			var r callRecord
			if rows.Scan(&raw) != nil || json.Unmarshal(raw, &r) != nil {
				return nil, 503
			}
			r.Limit, r.Rows, r.Times, r.Order = nil, nil, nil, nil
			r.expire(time.Now())
			calls = append(calls, r)
		}
		if rows.Err() != nil {
			return nil, 503
		}
		res["calls"], res["count"], res["size"] = calls, count, size
		return res, 200
	}
	rows, e := tx.Query("SELECT channel,project,tool,outcome,duration,started FROM calls"+where, args...)
	if e != nil {
		return nil, 503
	}
	defer rows.Close()
	groups := map[string]map[string]*totals{"channel": {}, "project": {}, "tool": {}, "day": {}, "outcome": {}}
	var all totals
	for rows.Next() {
		var channel, project, tool, state string
		var duration sql.NullInt64
		var start int64
		if rows.Scan(&channel, &project, &tool, &state, &duration, &start) != nil {
			return nil, 503
		}
		if project == "" {
			project = "~"
		}
		channel = names[channel]
		all.add(state, duration)
		for key, value := range map[string]string{"channel": channel, "project": project, "tool": tool, "day": time.Unix(0, start).UTC().Format(time.DateOnly), "outcome": state} {
			if groups[key][value] == nil {
				groups[key][value] = &totals{}
			}
			groups[key][value].add(state, duration)
		}
	}
	if rows.Err() != nil {
		return nil, 503
	}
	res["groups"], res["totals"] = groups, all
	if q.Get("diagnostics") == "1" {
		sample, err := recentTools(tx, where, args, all.Count)
		if err != nil {
			return nil, 503
		}
		res["diagnostics"] = sample
	}
	return res, 200
}
