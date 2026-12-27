package main

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

type valueFilter struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Channel string `json:"channel"`
	Tool    string `json:"tool"`
	Project string `json:"project"`
}

func (q valueFilter) window(today time.Time) (time.Time, time.Time, bool) {
	var err error
	to := today.AddDate(0, 0, 1)
	if q.To != "" {
		if to, err = time.Parse(time.DateOnly, q.To); err != nil {
			return time.Time{}, time.Time{}, false
		}
	}
	from := to.AddDate(0, 0, -30)
	if q.From != "" {
		if from, err = time.Parse(time.DateOnly, q.From); err != nil {
			return time.Time{}, time.Time{}, false
		}
	}
	return from, to, from.Year() >= 1970 && to.Year() <= 2261 && from.Before(to)
}

// A task can have different ratings on multiple tools and bindings. Each
// category counts that task at most once, even across days and projects.
type taskRatings struct {
	helped, missing, workaround, successWithWorkaround bool
}

type valueSample struct {
	calls    totals
	linked   int
	projects map[string]bool
	tasks    map[string]taskRatings
}

func newValueSample() *valueSample {
	return &valueSample{projects: map[string]bool{}, tasks: map[string]taskRatings{}}
}

func (s *valueSample) addLink(task, outcome, rating string) {
	s.linked++
	flags := s.tasks[task]
	if outcome != "active" {
		switch rating {
		case "helped":
			flags.helped = true
		case "missing":
			flags.missing = true
		case "workaround":
			flags.workaround = true
			flags.successWithWorkaround = flags.successWithWorkaround || outcome == "success"
		}
	}
	s.tasks[task] = flags
}

func (s *valueSample) summary() object {
	var rated, helped, missing, workaround, successful int
	for _, flags := range s.tasks {
		if flags.helped || flags.missing || flags.workaround {
			rated++
		}
		if flags.helped {
			helped++
		}
		if flags.missing {
			missing++
		}
		if flags.workaround {
			workaround++
		}
		if flags.successWithWorkaround {
			successful++
		}
	}
	var coverage any
	if len(s.tasks) != 0 {
		coverage = float64(rated) / float64(len(s.tasks))
	}
	c := s.calls
	return object{
		"calls": c.Count, "success": c.Success, "errors": c.Errors, "active": c.Active,
		"denied": c.Denied, "cancelled": c.Cancelled, "unknown": c.Unknown,
		"linked_calls": s.linked, "unlinked_calls": c.Count - s.linked,
		"tasks": len(s.tasks), "projects": len(s.projects), "rated_tasks": rated, "coverage": coverage,
		"helped": helped, "missing": missing, "workaround": workaround, "success_with_workaround": successful,
	}
}

func (h *callHistory) valueReport(ctx context.Context, q valueFilter) (object, int) {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	from, to, valid := q.window(today)
	if !valid {
		return nil, 400
	}
	if h.db == nil {
		return nil, 503
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 503
	}
	defer tx.Rollback()
	args := []any{}
	for name, info := range h.allowed() {
		if info.obsolete || q.Channel != "" && q.Channel != name {
			continue
		}
		args = append(args, info.storageKey(name))
		if info.linkedKey != "" {
			args = append(args, info.linkedKey)
		}
	}
	if q.Channel != "" && len(args) == 0 {
		return nil, 404
	}
	where := " WHERE d.n>0 AND d.channel IN (" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ") AND d.day>=? AND d.day<?"
	args = append(args, from.UnixNano(), to.UnixNano())
	if q.Tool != "" {
		where += " AND d.tool=?"
		args = append(args, q.Tool)
	}
	if q.Project != "" {
		if q.Project == "~" {
			q.Project = ""
		}
		where += " AND d.project=?"
		args = append(args, q.Project)
	}

	var since, gap, dailyGap int64
	var reason, dailyReason string
	if tx.QueryRow(`SELECT max(v.since,d.since),v.gap,v.reason,d.gap,d.reason
		FROM value_meta v JOIN daily_meta d ON v.id=d.id WHERE v.id=1`).Scan(&since, &gap, &reason, &dailyGap, &dailyReason) != nil {
		return nil, 503
	}
	if dailyGap > gap {
		gap, reason = dailyGap, dailyReason
	}
	if lost := h.gap.Load(); lost > gap {
		gap, reason = lost, "history_gap"
	}
	var gapTime any
	if gap > 0 {
		gapTime = time.Unix(0, gap).UTC()
	}
	if gap == 0 || gap < from.UnixNano() {
		reason = ""
	} else if reason == "" {
		reason = "history_gap"
	}
	if from.UnixNano() < since && reason == "" {
		reason = "before_collection"
	}
	result, err := readValueSamples(tx, where, args)
	if err != nil {
		return nil, 503
	}
	result["from"], result["to"] = from.Format(time.DateOnly), to.Format(time.DateOnly)
	result["since"], result["gap"] = time.Unix(0, since).UTC(), gapTime
	result["partial"], result["reason"] = reason != "", reason
	result["incomplete_day"] = !from.After(today) && to.After(today)
	return result, 200
}

// Group IDs keep repeated polls in the call count while the task sets above
// collapse their links. No card bodies or channel identifiers enter the report.
func readValueSamples(tx *sql.Tx, where string, args []any) (object, error) {
	rows, err := tx.Query(`SELECT d.id,d.project,d.tool,d.outcome,d.n,d.mode,d.proxy,d.build,d.epf,
		coalesce(v.task,''),coalesce(r.rating,'')
		FROM daily d LEFT JOIN value_calls v ON v.daily_id=d.id
		LEFT JOIN value_ratings r ON r.task=v.task AND r.channel=d.channel AND r.tool=d.tool`+
		where+" ORDER BY d.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := newValueSample()
	byTool, byProject := map[string]*valueSample{}, map[string]*valueSample{}
	versions := map[[4]string]int{}
	var previous int64
	for rows.Next() {
		var id int64
		var project, tool, outcome, task, rating string
		var n int
		var v [4]string
		if err = rows.Scan(&id, &project, &tool, &outcome, &n, &v[0], &v[1], &v[2], &v[3], &task, &rating); err != nil {
			return nil, err
		}
		if byTool[tool] == nil {
			byTool[tool] = newValueSample()
		}
		if byProject[project] == nil {
			byProject[project] = newValueSample()
		}
		for _, sample := range []*valueSample{all, byTool[tool], byProject[project]} {
			// One daily row may have many links or none at all.
			if id != previous {
				sample.calls.addCounts(outcome, n, 0, 0)
				if project != "" {
					sample.projects[project] = true
				}
			}
			if task != "" {
				sample.addLink(task, outcome, rating)
			}
		}
		if id != previous {
			versions[v] += n
			previous = id
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	tools, projects := object{}, object{}
	findings, builds := []object{}, []object{}
	for _, name := range slices.Sorted(maps.Keys(byTool)) {
		summary := byTool[name].summary()
		tools[name] = summary
		if summary["rated_tasks"] == 0 {
			findings = append(findings, object{"tool": name, "action": "no_feedback"})
		}
		for _, category := range []string{"workaround", "missing", "helped"} {
			if summary[category] != 0 {
				action := category
				if category != "helped" {
					action = "review_" + category
				}
				findings = append(findings, object{"tool": name, "action": action})
			}
		}
	}
	number := 0
	for _, project := range slices.Sorted(maps.Keys(byProject)) {
		label := "unknown"
		if project != "" {
			number++
			label = "p" + strconv.Itoa(number)
		}
		projects[label] = byProject[project].summary()
	}
	for _, version := range slices.SortedFunc(maps.Keys(versions), func(a, b [4]string) int { return slices.Compare(a[:], b[:]) }) {
		builds = append(builds, object{"mode": version[0], "proxy": version[1], "build": version[2], "epf": version[3], "calls": versions[version]})
	}
	return object{"total": all.summary(), "tools": tools, "projects": projects, "versions": builds, "findings": findings}, nil
}
