package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const profileKeyHeader = "X-Toolkit-Profile-Key"

func profileTools() []*mcp.Tool {
	id := object{"type": "string", "format": "uuid"}
	offset := object{"type": "integer", "minimum": 0}
	limit := object{"type": "integer", "minimum": 1, "maximum": 200}
	tool := func(name, desc string, props object, required ...string) *mcp.Tool {
		schema := object{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			schema["required"] = required
		}
		return &mcp.Tool{Name: "debug_measure_" + name, Description: desc, InputSchema: schema}
	}
	return []*mcp.Tool{
		tool("list", "List completed channel profiles, newest first.", object{"offset": offset, "limit": object{"type": "integer", "minimum": 1, "maximum": 100}}),
		tool("pin", "Pin or unpin a channel profile. Unpin restores its original seven-day expiry.", object{"measurement_id": id, "pinned": object{"type": "boolean"}}, "measurement_id", "pinned"),
		tool("delete", "Permanently delete a saved profile from this channel.", object{"measurement_id": id}, "measurement_id"),
		tool("extend", "Extend the active measurement by timeout_seconds.", object{"measurement_id": id, "timeout_seconds": object{"type": "integer", "minimum": 1, "maximum": 86400}}, "measurement_id", "timeout_seconds"),
		tool("recover", "Reclaim active measurement using the same private X-Toolkit-Profile-Key HTTP header.", object{"measurement_id": id}, "measurement_id"),
		tool("compare", "Compare saved profiles for the same named scenario and infobase. Delta is after minus before.", object{"before_id": id, "after_id": id, "offset": offset, "limit": limit}, "before_id", "after_id"),
	}
}

func profileKey(extra *mcp.RequestExtra) [32]byte {
	if extra != nil {
		key := extra.Header.Get(profileKeyHeader)
		if len(key) >= 32 {
			return sha256.Sum256([]byte(key))
		}
	}
	return [32]byte{}
}

func (d *fileDebugger) cancelTimer() {
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
}

func (d *fileDebugger) schedule(m *measurement) {
	d.cancelTimer()
	deadline := m.meta.Deadline
	d.timer = time.AfterFunc(time.Until(deadline), func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.session == nil || d.session.measure != m || !m.active || !deadline.Equal(m.meta.Deadline) {
			return
		}
		d.finishProfile("timeout")
		d.release()
		d.removeBinding()
	})
}

// Only called under d.mu. Complete even if the requesting HTTP client went away.
func (d *fileDebugger) finalize(m *measurement, reason string) (object, error) {
	d.cancelTimer()
	ctx, cancel := context.WithTimeout(context.Background(), 16*time.Second)
	defer cancel()
	_, err := d.session.stopMeasure(ctx)
	if err != nil && m.active && reason == "manual" {
		// Keep the deadline alive while stop acknowledgement is uncertain.
		d.schedule(m)
		return nil, err
	}
	if err != nil {
		m.problem = "stop or delivery unconfirmed: " + err.Error()
		m.meta.Collection = "unknown"
	}
	if m.meta.Finished == nil {
		now := time.Now().UTC()
		m.meta.Finished = &now
		m.meta.Reason = reason
	}
	if saveErr := d.profiles.save(d.lane.name, m); saveErr != nil {
		m.persistFailed = true
		return nil, fmt.Errorf("cannot save profile; cached data may still be available: %w", saveErr)
	}
	m.persistFailed = false
	if err != nil {
		return nil, err
	}
	return m.page(measureQuery{})
}
func (d *fileDebugger) finishProfile(reason string) error {
	d.cancelTimer()
	if d.session == nil || d.session.measure == nil || !d.session.measure.active {
		return nil
	}
	if _, err := d.finalize(d.session.measure, reason); err != nil {
		log.Printf("profile %s: %v", reason, err)
		return err
	}
	return nil
}

func (d *fileDebugger) profileCall(ctx context.Context, owner, name string, raw json.RawMessage, extra *mcp.RequestExtra) (any, error) {
	if d.profiles == nil {
		return nil, errors.New("profile journal unavailable")
	}
	if owner == "" {
		return nil, errors.New("missing owner")
	}
	var a struct {
		ID       string `json:"measurement_id"`
		Before   string `json:"before_id"`
		After    string `json:"after_id"`
		Pin      *bool  `json:"pinned"`
		Timeout  int    `json:"timeout_seconds"`
		Scenario string `json:"scenario"`
		Limit    int    `json:"limit"`
		Offset   int    `json:"offset"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
	}
	var current *measurement
	if d.session != nil {
		current = d.session.measure
	}
	channel := d.lane.name
	switch name {
	case "debug_measure_list":
		return d.profiles.list(channel, a.Offset, a.Limit)
	case "debug_measure_results":
		if a.ID != "" && (current == nil || a.ID != current.id || !current.active) {
			var q measureQuery
			if err := json.Unmarshal(raw, &q); err != nil {
				return nil, err
			}
			saved, err := d.profiles.load(channel, a.ID)
			if err != nil {
				return nil, err
			}
			return saved.page(q)
		}
	case "debug_measure_pin", "debug_measure_delete":
		pin := a.Pin
		if name == "debug_measure_delete" {
			pin = nil
		} else if pin == nil {
			return nil, errors.New("missing pinned")
		}
		if err := d.profiles.change(channel, a.ID, pin); err != nil {
			return nil, err
		}
		if current != nil && current.id == a.ID {
			if pin != nil {
				current.meta.Pinned = *pin
			} else {
				current.deleted = true
				current.rows = nil
			}
		}
		return debugOK{Success: true}, nil
	case "debug_measure_compare":
		before, err := d.profiles.load(channel, a.Before)
		if err != nil {
			return nil, err
		}
		after, err := d.profiles.load(channel, a.After)
		if err != nil {
			return nil, err
		}
		return compareProfiles(before, after, a.Offset, a.Limit)
	case "debug_measure_recover":
		key := profileKey(extra)
		if current == nil || !current.active || a.ID != current.id || key == [32]byte{} || subtle.ConstantTimeCompare(key[:], d.recovery[:]) != 1 {
			return nil, errors.New("active measurement unavailable or recovery not authorized")
		}
		d.owner = owner
		return current.meta, nil
	}
	if d.session == nil || d.owner != owner {
		return nil, errors.New("debug_attach or recover from this session first")
	}
	if current != nil && current.deleted && name != "debug_measure_clear" {
		return nil, errors.New("profile deleted; clear or detach")
	}
	if current != nil && current.meta.Finished != nil && !current.meta.Pinned && !current.meta.Finished.After(d.profiles.now().Add(-profileRetention)) && name != "debug_measure_clear" {
		return nil, errors.New("profile expired; clear or detach")
	}
	switch name {
	case "debug_measure_start":
		if a.Timeout == 0 {
			a.Timeout = 600
		}
		if a.Timeout < 1 || a.Timeout > 86400 || utf8.RuneCountInString(a.Scenario) > 256 {
			return nil, errors.New("invalid timeout or scenario")
		}
		v, err := d.callMeasure(ctx, owner, d.number, name, raw)
		if err != nil {
			if current == nil && d.session.measure != nil {
				d.release()
			}
			return nil, err
		}
		m := d.session.measure
		now := time.Now().UTC()
		m.meta = profileMeta{ID: m.id, Scenario: strings.TrimSpace(a.Scenario), Base: d.session.target.BaseID, Started: now, Deadline: now.Add(time.Duration(a.Timeout) * time.Second), Reason: "active", Collection: "recording", Partial: true}
		d.recovery = profileKey(extra)
		m.checkpoint = func() error { return d.profiles.save(channel, m) }
		if err := m.checkpoint(); err != nil {
			d.release()
			return nil, fmt.Errorf("cannot persist profile start: %w", err)
		}
		d.schedule(m)
		out := v.(object)
		out["profile"] = m.meta
		out["recoverable"] = d.recovery != [32]byte{}
		return out, nil
	case "debug_measure_extend":
		if current == nil || !current.active || current.id != a.ID || a.Timeout < 1 || a.Timeout > 86400 || time.Now().After(current.meta.Deadline) {
			return nil, errors.New("invalid extension or expired measurement")
		}
		prev := current.meta.Deadline
		current.meta.Deadline = prev.Add(time.Duration(a.Timeout) * time.Second)
		if err := current.checkpoint(); err != nil {
			current.meta.Deadline = prev
			return nil, err
		}
		d.schedule(current)
		return current.meta, nil
	case "debug_measure_stop":
		if current == nil {
			return nil, errors.New("no measurement")
		}
		if err := current.checkID(a.ID); err != nil {
			return nil, err
		}
		if current.settled && current.meta.Finished != nil && !current.persistFailed {
			return current.page(measureQuery{})
		}
		return d.finalize(current, "manual")
	}
	return d.callMeasure(ctx, owner, d.number, name, raw)
}
