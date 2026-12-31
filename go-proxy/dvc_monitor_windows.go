package main

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"time"
)

// Only the monitor of this local profile may observe its routes.
// The SDK token does not authorize the monitor. Publish under the router lock,
// just like the registry, before exposing a new route to MCP.
func (h *dvcHub) connectMonitor(m *proxyMonitor) {
	if m == nil || (m.usePassword && m.password == nil) {
		return
	}
	// File discovery can already be publishing a new visibility snapshot.
	if h.registry != nil {
		h.registry.mu.Lock()
		defer h.registry.mu.Unlock()
	}
	h.monitor = m
	m.dvc = h
	m.rdpJournal = h.j
	for _, r := range h.routes {
		m.includeDVC(r)
	}
}

func dvcHistoryKey(profile, binding, principal, db, name string) string {
	return fmt.Sprintf("dvc:%x", sha256.Sum256([]byte(profile+":"+binding+":"+principal+":"+db+":"+name)))
}

func (m *proxyMonitor) includeDVC(r *dvcRoute) {
	c := m.configured[r.name]
	if m.explicitScope && c.Connection != "rdp_dvc" {
		return
	}
	c.Connection, c.dvc = "rdp_dvc", r
	// ':' cannot occur in a legacy channel name. No raw owner IDs in history.
	c.historyKey = dvcHistoryKey(r.h.proxy, r.binding, r.principal, r.db, r.name)
	if !m.explicitScope && r.linkedLocalJournal() != nil {
		c.linkedKey = r.name
	}
	scope := maps.Clone(m.visible())
	scope[r.name] = c.withLabel(m.labels[r.name])
	m.history.extra.Store(&scope)
	// includeDVC may already hold r.mu. Only Ready publishes negotiated
	// extensions for this generation, never an unconfirmed Hello.
	m.publishCatalog(r.name, r, catalogObservation{toolPublication: r.legacyPublication})
}

func (r *dvcRoute) monitorView() object {
	return r.monitorSnapshot(false)
}

func (r *dvcRoute) monitorSnapshot(detail bool) object {
	r.mu.Lock()
	defer r.mu.Unlock()
	action := "none"
	switch r.reason {
	case "consumer_unavailable":
		action = "reconnect_rdp"
	case "stopping", "syncing":
		action = "wait_for_reconciliation"
	case "channel_busy":
		action = "wait_for_result"
	case "reconciliation_required", "storage_unavailable", "protocol_error", "stale_generation", "access_denied":
		action = "verify_previous_execution"
	}
	if r.stage == "awaiting_approval" {
		action = "check_approval"
	}
	row := object{"transport": "rdp_dvc", "registration": "bound", "version": 1, "link": r.linkLocked(),
		"can_dispatch": r.ready, "stage": r.stage, "reason": r.reason, "action": action}
	if r.protectedOnly {
		row["rebound"] = true
	}
	r.readinessLocked(row, time.Now())
	if r.active != nil {
		registrationTime(row, r.active.registered, time.Now())
		build, _ := r.active.monitorFields["epf_version"].(string)
		addOverview(row, build, r.active.monitorFields)
		row["session_count"] = 1
		if detail {
			maps.Copy(row, r.active.monitorFields)
		}
	} else {
		row["session_count"] = 0
		if detail && r.lastConnection.fields != nil {
			row["last_connection"] = r.lastConnection.fields
		}
	}
	if !r.seen.IsZero() {
		row["lastSeen"] = r.seen.UTC()
	}
	return row
}

func (r *dvcRoute) contact(at time.Time) {
	r.mu.Lock()
	r.seen = at
	r.mu.Unlock()
}

// Only receipt of Ready completes reconciliation. The review itself must
// not update the original command: normal Resume can still deliver a result.
func (r *dvcRoute) recordReconciled(id string) {
	m := r.h.monitor
	if m == nil {
		return
	}
	c := m.visible()[r.name]
	if c.dvc != r || c.obsolete {
		return
	}
	m.history.enqueue(callEvent{Channel: r.name, sourceKey: c.storageKey(r.name), Job: id, Stage: "reconciled",
		Operation: id, OperationState: "unknown", operationView: operationView{
			ExecutionOutcome: "unknown", DeliveryStatus: "reconciled", ResultReason: "reconciled_unknown", ResultAvailable: new(bool)}})
}

// Correlate a resumed result to its original submission, even after a proxy
// restart. A status lookup or an idempotent retry never acquires the job ID.
func (s *dvcSession) record(e callEvent) {
	r := s.route
	m := r.h.monitor
	if m == nil || m.visible()[r.name].dvc != r {
		return
	}
	e.Channel, e.Job = r.name, s.current.key.Operation
	if s.current.ctx == nil {
		m.history.enqueue(e)
	} else {
		traceFrom(s.current.ctx).event(e)
	}
}
