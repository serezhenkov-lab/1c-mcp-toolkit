package main

import (
	"errors"
	"sort"
	"strings"
)

type profileDelta struct {
	measureKey
	Status     string      `json:"status"`
	Before     *measureRow `json:"before,omitempty"`
	After      *measureRow `json:"after,omitempty"`
	Difference object      `json:"delta,omitempty"`
}

func comparableLine(k measureKey) bool {
	return k.Module.ObjectID != "" && k.Module.PropertyID != "" && k.Module.Version != ""
}

// extId can change on each run. Without a proven mapping leave those rows
// unmatched instead of guessing by source position.
func compareProfiles(a, b *measurement, offset, limit int) (object, error) {
	if limit == 0 {
		limit = 50
	}
	if offset < 0 || limit < 1 || limit > 200 {
		return nil, errors.New("invalid comparison page")
	}
	if a.meta.Base == "" || !strings.EqualFold(a.meta.Base, b.meta.Base) {
		return nil, errors.New("profiles require the same known infobase")
	}
	if a.meta.Scenario == "" || a.meta.Scenario != b.meta.Scenario {
		return nil, errors.New("profiles require the same named scenario")
	}
	types := func(m *measurement) string {
		var names []string
		for _, t := range m.targets {
			names = append(names, t.Type)
		}
		sort.Strings(names)
		return strings.Join(names, ",")
	}
	if types(a) != types(b) {
		return nil, errors.New("different debug target sets")
	}
	rows := make([]profileDelta, 0, len(a.rows))
	matched := 0
	for k, x := range a.rows {
		y := b.rows[k]
		r := profileDelta{measureKey: k, Before: x, After: y, Status: "missing_after_or_version_changed"}
		if y != nil {
			r.Status = "unverified_module"
			if comparableLine(k) {
				r.Status = "matched"
				matched++
				r.Difference = object{"count": int64(y.Count) - int64(x.Count), "total_ms": y.Total - x.Total, "self_ms": y.Self - x.Self}
				if x.Self > 0 {
					r.Difference["self_percent"] = (y.Self - x.Self) * 100 / x.Self
				}
				if x.Total > 0 {
					r.Difference["total_percent"] = (y.Total - x.Total) * 100 / x.Total
				}
			}
		}
		rows = append(rows, r)
	}
	for k, y := range b.rows {
		if a.rows[k] == nil {
			rows = append(rows, profileDelta{measureKey: k, Status: "missing_before_or_version_changed", After: y})
		}
	}
	weight := func(r profileDelta) float64 {
		if r.Difference == nil {
			return -1
		}
		n := r.After.Self - r.Before.Self
		if n < 0 {
			return -n
		}
		return n
	}
	sort.Slice(rows, func(i, j int) bool {
		x, y := weight(rows[i]), weight(rows[j])
		if x != y {
			return x > y
		}
		return lessMeasureKey(rows[i].measureKey, rows[j].measureKey)
	})
	start := min(len(rows), offset)
	end := min(len(rows), start+limit)
	out := object{"before": a.meta, "after": b.meta, "partial": a.partial() || b.partial(), "matched": matched, "unmatched": len(rows) - matched, "rows": rows[start:end], "total_rows": len(rows), "has_more": end < len(rows), "completeness_confirmed": false}
	if end < len(rows) {
		out["next_offset"] = end
	}
	return out, nil
}
