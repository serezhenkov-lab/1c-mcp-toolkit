package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Each packet has its own clock. Convert ticks before aggregating separate packets.
type measurePacket struct {
	ID          string     `xml:"sessionID"`
	Target      dbgsTarget `xml:"targetID"`
	Hz          uint64     `xml:"performanceFrequency"`
	Total       uint64     `xml:"totalDurability"`
	Independent float64    `xml:"totalIndepServerWorkTime"`
	Modules     []struct {
		ID    measureModule `xml:"moduleID"`
		Lines []struct {
			Number int    `xml:"lineNo"`
			Count  uint64 `xml:"frequency"`
			Total  uint64 `xml:"durability"`
			Self   uint64 `xml:"pureDurability"`
			Server int    `xml:"serverCallSignal"`
		} `xml:"lineInfo"`
	} `xml:"moduleData"`
}

type measureModule struct {
	dbgsModule
	Version       string `xml:"version" json:"version,omitempty"`
	Extension     string `xml:"extId" json:"ext_id,omitempty"`
	ExtensionName string `xml:"extensionName" json:"extension_name,omitempty"`
}

type measureKey struct {
	Target string        `json:"target_type"`
	Module measureModule `json:"module"`
	Line   int           `json:"line"`
}

type measureRow struct {
	measureKey
	Hz         uint64  `json:"ticks_per_second,omitempty"`
	TotalTicks uint64  `json:"total_ticks,omitempty"`
	SelfTicks  uint64  `json:"self_ticks,omitempty"`
	Count      uint64  `json:"count"`
	Total      float64 `json:"total_ms"`
	Self       float64 `json:"self_ms"`
	Server     bool    `json:"server_call"`
}

type measuredTarget struct {
	dbgsTarget
	Packets     int     `json:"packets"`
	Total       float64 `json:"total_ms"`
	Independent float64 `json:"independent_server_ms"`
}

// Owned by the debug UI. All access, including ping and detach, holds localDebugger.mu.
type measurement struct {
	deleted       bool
	persistFailed bool
	lineBytes     int
	meta          profileMeta
	settled       bool
	checkpoint    func() error
	id            string
	active        bool
	targets       []measuredTarget
	rows          map[measureKey]*measureRow
	problem       string
}

const maxMeasureRows = 100000

func (m *measurement) accept(e dbgsEvent) {
	if e.Measure == nil && e.MeasureStr != "" {
		m.problem = "unsupported measureStr payload"
		return
	}
	if e.Kind == "targetQuit" || e.Kind == "DBGUIExtCmdInfoQuit" {
		for _, t := range m.targets {
			if strings.EqualFold(t.ID, e.Target.ID) {
				m.problem = "debug target closed: " + t.Type
			}
		}
		return
	}
	p := e.Measure
	if p == nil || !strings.EqualFold(p.ID, m.id) || e.Kind != "measureResultProcessing" {
		return
	}
	for i := range m.targets {
		t := &m.targets[i]
		if !strings.EqualFold(t.ID, p.Target.ID) || !strings.EqualFold(t.ID, e.Target.ID) ||
			t.Type != p.Target.Type || t.Number != p.Target.Number ||
			!strings.EqualFold(t.SessionID, p.Target.SessionID) || !strings.EqualFold(t.BaseID, p.Target.BaseID) {
			continue
		}
		if math.IsNaN(p.Independent) || math.IsInf(p.Independent*1000, 0) || p.Independent < 0 {
			m.problem = "invalid independent server duration"
			return
		}
		if p.Hz == 0 {
			m.problem = "missing performance frequency"
			return
		}
		ms := func(n uint64) float64 { return float64(n) * 1000 / float64(p.Hz) }
		t.Packets++
		t.Total += ms(p.Total)
		t.Independent += p.Independent * 1000
		for _, mod := range p.Modules {
			if mod.ID.Type == "" {
				mod.ID.Type = "ConfigModule"
			}
			// The module identifier is repeated in every exported row.
			encoded, _ := json.Marshal(mod.ID)
			if len(encoded) > 8192 {
				m.problem = "oversized module identifier"
				continue
			}
			for _, line := range mod.Lines {
				if line.Number < 1 || line.Count == 0 {
					continue
				}
				key := measureKey{t.Type, mod.ID, line.Number}
				r := m.rows[key]
				if r == nil {
					if len(m.rows) >= maxMeasureRows {
						m.problem = "profile exceeds 100000 distinct lines"
						return
					}
					r = &measureRow{measureKey: key, Hz: p.Hz}
					m.lineBytes += len(encoded) + 384
					if m.lineBytes > profileBytes-(1<<20) {
						m.problem = "profile storage limit reached"
						return
					}
					m.rows[key] = r
				}
				// Raw ticks from different clock domains cannot be added.
				if r.Hz == p.Hz {
					r.TotalTicks += line.Total
					r.SelfTicks += line.Self
				} else {
					r.Hz, r.TotalTicks, r.SelfTicks = 0, 0, 0
				}
				r.Count += line.Count
				r.Total += ms(line.Total)
				r.Self += ms(line.Self)
				r.Server = r.Server || line.Server != 0
			}
		}
		return
	}
}

func (m *measurement) allReceived() bool {
	for _, t := range m.targets {
		if t.Packets == 0 {
			return false
		}
	}
	return true
}

type measureQuery struct {
	ID      string `json:"measurement_id"`
	Exclude string `json:"exclude_object_id"`
	Target  string `json:"target_type"`
	Object  string `json:"object_id"`
	Sort    string `json:"sort_by"`
	Calls   bool   `json:"server_calls_only"`
	Limit   int    `json:"limit"`
	Offset  int    `json:"offset"`
}

func (m *measurement) page(q measureQuery) (object, error) {
	if err := m.checkID(q.ID); err != nil {
		return nil, err
	}
	if q.Limit < 0 || q.Limit > 200 || q.Offset < 0 {
		return nil, errors.New("limit must be 1..200 and offset nonnegative")
	}
	if q.Limit == 0 {
		q.Limit = 50
	}
	if q.Sort == "" {
		q.Sort = "self_ms"
	}
	if q.Sort != "total_ms" && q.Sort != "self_ms" && q.Sort != "count" && q.Sort != "line" {
		return nil, errors.New("invalid sort_by")
	}
	for _, filter := range []*string{&q.Object, &q.Exclude} {
		if *filter == "" {
			continue
		}
		id, err := uuid.Parse(*filter)
		if err != nil {
			return nil, errors.New("invalid object_id")
		}
		*filter = id.String()
	}
	rows := make([]*measureRow, 0)
	for _, r := range m.rows {
		if q.Exclude != "" && strings.EqualFold(q.Exclude, r.Module.ObjectID) {
			continue
		}
		if q.Target != "" && q.Target != r.Target || q.Object != "" && !strings.EqualFold(q.Object, r.Module.ObjectID) || q.Calls && !r.Server {
			continue
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch q.Sort {
		case "total_ms":
			if a.Total != b.Total {
				return a.Total > b.Total
			}
		case "self_ms":
			if a.Self != b.Self {
				return a.Self > b.Self
			}
		case "count":
			if a.Count != b.Count {
				return a.Count > b.Count
			}
		case "line":
			if a.Line != b.Line {
				return a.Line < b.Line
			}
		}
		return lessMeasureKey(a.measureKey, b.measureKey)
	})
	start := min(q.Offset, len(rows))
	end := min(start+q.Limit, len(rows))
	result := object{"measurement_id": m.id, "active": m.active, "targets": m.targets, "all_targets_received": m.allReceived(), "sort_by": q.Sort,
		"partial": m.partial(), "total_rows": len(rows), "rows": rows[start:end], "has_more": end < len(rows)}
	if end < len(rows) {
		result["next_offset"] = end
	}
	result["collection"] = m.meta.Collection
	result["profile"] = m.meta
	result["completeness_confirmed"] = false
	if m.meta.DeliveryError != "" {
		result["warning"] = m.meta.DeliveryError
	}
	if m.problem != "" {
		result["warning"] = m.problem
	}
	return result, nil
}

func (m *measurement) checkID(id string) error {
	if id != "" && !strings.EqualFold(m.id, id) {
		return errors.New("measurement_id does not match the current profile")
	}
	return nil
}

func (s *dbgsSession) setMeasure(ctx context.Context, id string) error {
	return s.command(ctx, "setMeasureMode", "<measureModeSeanceID>"+id+"</measureModeSeanceID>")
}

func (s *dbgsSession) peer(ctx context.Context, attach bool) error {
	if len(s.measure.targets) < 2 {
		return nil
	}
	return s.command(ctx, "attachDetachDbgTargets", fmt.Sprintf(`<attach>%t</attach><id xsi:type="bd:DebugTargetIdLight"><bd:id>%s</bd:id></id>`, attach, s.measure.targets[1].ID))
}

func (s *dbgsSession) startMeasure(ctx context.Context, server bool) (object, error) {
	if s.measure != nil {
		return nil, errors.New("stop and clear the previous measurement first")
	}
	m := &measurement{id: uuid.NewString(), targets: []measuredTarget{{dbgsTarget: s.target}}, rows: make(map[measureKey]*measureRow)}
	if server {
		if s.target.Type != "Client" && s.target.Type != "ManagedClient" {
			return nil, errors.New("include_server requires a client attachment")
		}
		kind := debugFileServerTarget
		if s.client.clusterServer {
			kind = debugClusterServerTarget
		}
		other, err := s.findTarget(ctx, s.target.Number, debugTargetOptions{TargetType: kind})
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(other.SessionID, s.target.SessionID) || !strings.EqualFold(other.BaseID, s.target.BaseID) || other.ID == s.target.ID {
			return nil, errors.New("debug session changed before measurement")
		}
		m.targets = append(m.targets, measuredTarget{dbgsTarget: other})
	}
	s.measure = m
	if err := s.peer(ctx, true); err != nil {
		return nil, fmt.Errorf("server attachment not confirmed; detach before retrying: %w", err)
	}
	// A lost response may mean that the mode is already on. Keep ownership for cleanup.
	m.active = true
	if err := s.setMeasure(ctx, m.id); err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		stopErr := s.setMeasure(cleanup, uuid.Nil.String())
		if stopErr == nil {
			m.active = false
			if releaseErr := s.peer(cleanup, false); releaseErr == nil {
				s.measure = nil
			} else {
				stopErr = releaseErr
			}
		}
		return nil, fmt.Errorf("start not confirmed; detach before retrying: %w", errors.Join(err, stopErr))
	}
	return object{"measurement_id": m.id, "active": true, "targets": m.targets}, nil
}

func (s *dbgsSession) stopMeasure(ctx context.Context) (object, error) {
	m := s.measure
	if m.active {
		if err := s.setMeasure(ctx, uuid.Nil.String()); err != nil {
			return nil, err
		}
		m.active = false
	}
	// There is no final-packet marker. Drain until a quiet interval even after
	// both targets replied. Never replay setMeasureMode for a stopped profile.
	if m.settled {
		return m.page(measureQuery{})
	}
	m.meta.Collection = "waiting"
	deadline := time.Now().Add(7 * time.Second)
	quiet := time.Now()
	for time.Now().Before(deadline) {
		events, err := s.ping(ctx)
		if err != nil {
			m.meta.Collection = "transport_error"
			m.meta.DeliveryError = err.Error()
			if strings.Contains(err.Error(), "exceeds") || strings.Contains(err.Error(), "XML") {
				m.problem = "profile packet could not be read: " + err.Error()
			}
			result, _ := m.page(measureQuery{})
			result["partial"] = true
			result["warning"] = err.Error()
			return result, nil
		}
		if len(events) > 0 {
			quiet = time.Now()
			if m.checkpoint != nil {
				if err := m.checkpoint(); err != nil {
					m.problem = "checkpoint failed: " + err.Error()
				}
			}
		}
		if m.allReceived() && time.Since(quiet) >= 500*time.Millisecond {
			m.settled = true
			m.meta.Collection = "quiet_interval"
			m.meta.DeliveryError = ""
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !m.settled {
		m.meta.Collection = "deadline"
	}
	return m.page(measureQuery{})
}

func measureTools() []*mcp.Tool {
	tool := func(name, desc string, props object) *mcp.Tool {
		if name != "start" {
			props["measurement_id"] = object{"type": "string", "format": "uuid", "description": "If supplied, reject stale requests for another measurement."}
		}
		return &mcp.Tool{Name: "debug_measure_" + name, Description: desc, InputSchema: object{"type": "object", "properties": props, "additionalProperties": false}}
	}
	return []*mcp.Tool{
		tool("start", "Start a 1C line profile after debug_attach. Set include_server for both client and server.", object{"include_server": object{"type": "boolean"}, "timeout_seconds": object{"type": "integer", "minimum": 1, "maximum": 86400}, "scenario": object{"type": "string", "maxLength": 256}}),
		tool("stop", "Stop profiling and return the slowest lines. Retry to collect missing targets.", object{}),
		tool("results", "Read cached line metrics in ms. Default self_ms descending. Page with offset. Exclude the Toolkit object to focus on application code.", object{
			"exclude_object_id": object{"type": "string", "format": "uuid"},
			"limit":             object{"type": "integer", "minimum": 1, "maximum": 200}, "offset": object{"type": "integer", "minimum": 0},
			"target_type": object{"type": "string", "enum": []string{"ManagedClient", "Client", "Server", "ServerEmulation"}},
			"object_id":   object{"type": "string", "format": "uuid"}, "server_calls_only": object{"type": "boolean"},
			"sort_by": object{"type": "string", "enum": []string{"total_ms", "self_ms", "count", "line"}},
		}),
		tool("clear", "Discard a stopped profile and release the extra server target.", object{}),
	}
}

func (d *localDebugger) callMeasure(ctx context.Context, owner string, number int, name string, args json.RawMessage) (any, error) {
	s := d.session
	if s == nil || d.owner != owner || s.target.Number != number {
		return nil, errors.New("debug_attach from this MCP session first")
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	decode := func(v any) error {
		dec := json.NewDecoder(bytes.NewReader(args))
		dec.DisallowUnknownFields()
		return dec.Decode(v)
	}
	if name == "debug_measure_start" {
		var options struct {
			Server   bool   `json:"include_server"`
			Timeout  int    `json:"timeout_seconds"`
			Scenario string `json:"scenario"`
		}
		if err := decode(&options); err != nil {
			return nil, err
		}
		if len(d.frames) > 0 || d.breakpoint.Line != 0 {
			return nil, errors.New("resume and clear breakpoints before profiling")
		}
		return s.startMeasure(ctx, options.Server)
	}
	m := s.measure
	if m == nil {
		return nil, errors.New("no measurement in this session")
	}
	if name == "debug_measure_results" {
		var q measureQuery
		if err := decode(&q); err != nil {
			return nil, err
		}
		return m.page(q)
	}
	var ref struct {
		ID string `json:"measurement_id"`
	}
	if err := decode(&ref); err != nil {
		return nil, err
	}
	if err := m.checkID(ref.ID); err != nil {
		return nil, err
	}
	switch name {
	case "debug_measure_stop":
		return s.stopMeasure(ctx)
	case "debug_measure_clear":
		if m.active {
			return nil, errors.New("stop the measurement first")
		}
		if err := s.peer(ctx, false); err != nil {
			return nil, err
		}
		s.measure = nil
		return debugOK{Success: true}, nil
	}
	return nil, errors.New("unknown measurement command")
}

func lessMeasureKey(a, b measureKey) bool {
	if a.Target != b.Target {
		return a.Target < b.Target
	}
	if a.Module != b.Module {
		x, y := a.Module, b.Module
		for _, pair := range [][2]string{{x.ObjectID, y.ObjectID}, {x.PropertyID, y.PropertyID}, {x.URL, y.URL}, {x.Version, y.Version}, {x.Extension, y.Extension}, {x.ExtensionName, y.ExtensionName}, {x.Type, y.Type}} {
			if pair[0] != pair[1] {
				return pair[0] < pair[1]
			}
		}
	}
	return a.Line < b.Line
}
