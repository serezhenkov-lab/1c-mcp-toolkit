package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

// Serialize catalog transitions with the existing history writer. A linked
// file/DVC handoff ends the previous interval, but never joins unrelated keys.
func writeCatalog(tx *sql.Tx, key string, info channelInfo, e callEvent) error {
	o := e.catalog
	names, err := json.Marshal(o.Names)
	if err != nil {
		return err
	}
	at := e.At.UnixNano()
	var listed any
	if o.Listed {
		listed = at
	}
	current := info.storageKey(e.Channel)
	var id, observed int64
	var same bool
	err = tx.QueryRow(`SELECT id,observed,channel=? AND project=? AND mode=? AND version=? AND build=? AND epf=? AND names=?
		FROM tool_intervals WHERE channel IN (?,?) AND ended IS NULL ORDER BY observed DESC LIMIT 1`,
		key, info.Project, o.Mode, o.Version, o.Build, o.EPF, string(names), current, info.linkedKey).Scan(&id, &observed, &same)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if id != 0 {
		// Samples produced concurrently may arrive out of order. A stale
		// callback must not reactivate the previous transport.
		if at < observed {
			return nil
		}
		if same {
			_, err := tx.Exec(`UPDATE tool_intervals SET observed=?,ready=?,listed=coalesce(?,listed)
				WHERE id=? AND (? OR ready IS NOT ? OR observed<=?)`,
				at, o.Ready, listed, id, o.Listed, o.Ready, at-int64(time.Minute))
			return err
		}
		if _, err = tx.Exec("UPDATE tool_intervals SET ended=? WHERE channel IN (?,?) AND ended IS NULL", at, current, info.linkedKey); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`INSERT INTO tool_intervals(channel,project,started,observed,mode,version,build,epf,names,ready,listed)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, key, info.Project, at, at, o.Mode, o.Version, o.Build, o.EPF, string(names), o.Ready, listed)
	return err
}

type toolAvailability struct {
	Name, State string
	Calls       *int
}

type catalogInterval struct {
	Channel, Project, Mode, Version, Build, EPF string
	From                                        time.Time
	To, Listed, Observed                        *time.Time
	Ready                                       *bool
	Tools                                       []toolAvailability
	counts                                      map[string]*toolAvailability
}

type catalogReport struct {
	Intervals          []*catalogInterval
	Partial, Truncated bool
	bySource           map[string][]*catalogInterval
}

func catalogTime(ns int64) *time.Time {
	t := time.Unix(0, ns).UTC()
	return &t
}

func (r *catalogReport) addCall(key, project, tool string, at int64) {
	// Intervals for a source are in descending start order.
	intervals := r.bySource[key]
	i := sort.Search(len(intervals), func(i int) bool { return intervals[i].From.UnixNano() <= at })
	if i == len(intervals) || intervals[i].Project != project || intervals[i].To != nil && at >= intervals[i].To.UnixNano() {
		r.Partial = true
		return
	}
	if item := intervals[i].counts[tool]; item != nil {
		// A gap invalidates an inferred zero, not the surviving records.
		if item.Calls == nil {
			item.Calls = new(int)
		}
		*item.Calls++
	}
}

// Read the inventory and the matching calls in the same transaction. The
// existing stats scan applies all call filters, including outcome and duration.
func readInventory(tx *sql.Tx, scope map[string]channelInfo, names map[string]string, q url.Values, from, to, since, gap int64) (*catalogReport, error) {
	const maxIntervals = 200
	r := &catalogReport{Intervals: []*catalogInterval{}, bySource: map[string][]*catalogInterval{}}
	keys := []any{}
	channels := map[string]channelInfo{}
	for name, info := range scope {
		if info.obsolete || q.Get("channel") != "" && q.Get("channel") != name {
			continue
		}
		keys = append(keys, info.storageKey(name))
		if info.linkedKey != "" {
			keys = append(keys, info.linkedKey)
		}
		channels[name] = info
	}
	if len(keys) == 0 || q.Get("to") != "" && to <= from {
		return r, nil
	}
	query := `SELECT channel,project,started,ended,observed,mode,version,build,epf,names,ready,listed
		FROM tool_intervals WHERE channel IN (` + strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + ") AND (ended IS NULL OR ended>?)"
	keys = append(keys, from)
	if to > 0 {
		query += " AND started<?"
		keys = append(keys, to)
	}
	project := q.Get("project")
	if project != "" {
		if project == "~" {
			project = ""
		}
		query += " AND project=?"
		keys = append(keys, project)
	}
	rows, err := tx.Query(query+" ORDER BY started DESC,id DESC LIMIT ?", append(keys, maxIntervals+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	filter := q.Get("tool")
	// A zero is meaningful only when the matching history is complete.
	add := func(i *catalogInterval, pub toolPublication, known bool) {
		i.counts = map[string]*toolAvailability{}
		tools := pub.Names
		if filter != "" {
			tools = []string{filter}
		}
		i.Tools = make([]toolAvailability, len(tools))
		for k, name := range tools {
			t := &i.Tools[k]
			t.Name, t.State = name, "unknown"
			if pub.Names != nil {
				t.State = "absent"
				if pub.contains(name) {
					t.State = "published"
					i.counts[name] = t
					if known {
						t.Calls = new(int)
					}
				}
			}
		}
		if !known || pub.Names == nil {
			r.Partial = true
		}
		r.Intervals = append(r.Intervals, i)
	}
	oldest := map[string]int64{}
	var gaps []*catalogInterval
	for rows.Next() {
		if len(r.Intervals) == maxIntervals {
			r.Truncated = true
			break
		}
		var key, raw string
		var start, observed int64
		var end, listed sql.NullInt64
		i := &catalogInterval{}
		if err = rows.Scan(&key, &i.Project, &start, &end, &observed, &i.Mode, &i.Version, &i.Build, &i.EPF, &raw, &i.Ready, &listed); err != nil {
			return nil, err
		}
		i.Channel = names[key]
		pub := toolPublication{}
		if err = json.Unmarshal([]byte(raw), &pub.Names); err != nil {
			return nil, err
		}
		if end.Valid && end.Int64 <= start {
			continue
		}
		i.From = *catalogTime(max(start, from))
		if end.Valid {
			i.To = catalogTime(end.Int64)
		}
		if to > 0 && (i.To == nil || to < i.To.UnixNano()) {
			i.To = catalogTime(to)
		}
		if listed.Valid && listed.Int64 >= from && (to == 0 || listed.Int64 < to) {
			i.Listed = catalogTime(listed.Int64)
		}
		if observed >= from && (to == 0 || observed < to) {
			i.Observed = catalogTime(observed)
		} else {
			i.Ready = nil
		}
		// A closed interval gives no evidence during a restart or a
		// disconnection. Do not project a project filter into another period.
		if next := oldest[i.Channel]; end.Valid && q.Get("project") == "" && (next == 0 || end.Int64 < next) {
			if next == 0 {
				next = to
			}
			if next == 0 || end.Int64 < next {
				g := &catalogInterval{Channel: i.Channel, From: *catalogTime(end.Int64)}
				if next != 0 {
					g.To = catalogTime(next)
				}
				gaps = append(gaps, g)
			}
		}
		oldest[i.Channel] = start
		r.bySource[key] = append(r.bySource[key], i)
		add(i, pub, i.From.UnixNano() >= max(since, gap))
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for name, info := range channels {
		if q.Get("project") != "" && project != info.Project {
			continue
		}
		start := oldest[name]
		if r.Truncated || start != 0 && (from == 0 || start <= from) {
			continue
		}
		// No reconstruction from historical calls or from the current
		// binary. Even a channel that never registered may be in scope.
		i := &catalogInterval{Channel: name, Project: info.Project, From: *catalogTime(from)}
		if from == 0 && (to == 0 || to > since) {
			i.From = *catalogTime(since)
		}
		if start != 0 {
			i.To = catalogTime(start)
		} else if to > 0 {
			i.To = catalogTime(to)
		}
		gaps = append(gaps, i)
	}
	for _, i := range gaps {
		if len(r.Intervals) == maxIntervals {
			r.Truncated = true
			r.Partial = true
			break
		}
		add(i, toolPublication{}, false)
	}
	slices.SortStableFunc(r.Intervals, func(a, b *catalogInterval) int { return b.From.Compare(a.From) })
	return r, nil
}
