package main

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpterminal"
)

// Both the authenticated launch and the DVC generation must be current.
type agentDebugProof struct {
	terminal *agentTerminal
	session  *agentSession
	launch   string
	kind     string
}

func (p *agentDebugProof) connected() bool {
	return p != nil && p.terminal.current(p.session.link.ID(), "debug_toolkit") == p.session &&
		p.terminal.hub.cfg.AgentTerminals[p.terminal.name].Access.Negotiated(p.session.link) == "development"
}

// Use the last receipt, never a synchronous query to a potentially stopped
// form. A completed launch or a lost proof immediately closes admission.
func (p *agentDebugProof) valid(generation string) bool {
	if !p.connected() {
		return false
	}
	t := p.terminal
	t.mu.Lock()
	job := t.jobs[p.launch]
	t.mu.Unlock()
	report, ok := job.result.(rdpterminal.Report)
	// A stopped form can remain connected without advertising a new READY.
	// Only a previous successful probe of this generation can set generation.
	return ok && job.debug && job.session == p.session.link.ID() && job.generation == generation &&
		(job.ready == "ready" || job.ready == "connected") && report.Operation.State == rdpops.Running && report.Process != nil &&
		report.Process.State == "running" && report.Process.Debug == "ready"
}

// Only the explicit readiness probe can reach this path. A background
// receipt check must not talk to a database or open a debugger UI.
func (t *agentTerminal) bindDebug(ctx context.Context, s *agentSession, launch string, job agentJob) {
	r, generation, state := t.route(s, job)
	if r == nil || generation != job.generation || (state != "ready_for_probe" && state != "connected") {
		return
	}
	r.mu.Lock()
	var d *dvcDebugger
	if r.active != nil && r.active.gen == generation && r.active.formServer != nil {
		d = r.active.debug
	}
	r.mu.Unlock()
	if d == nil || !d.config.AutoInfobaseID || !d.mu.TryLock() {
		return
	}
	proof := agentDebugProof{terminal: t, session: s, launch: launch}
	// Never stall a status request behind an active debugger or repin an
	// established target. Replaying the same launch may restore its link.
	skip := d.session != nil || d.proof != nil && (d.proof.terminal != t || d.proof.launch != launch || d.proof.session == s)
	d.mu.Unlock()
	if skip {
		return
	}
	current := func() bool {
		if !proof.connected() || t.current(job.session, "ensure_toolkit") != s {
			return false
		}
		route, gen, status := t.route(s, job)
		return route == r && gen == generation && (status == "connected" || status == "ready_for_probe")
	}
	request := rdpterminal.DebugRequest{LaunchID: launch, Channel: job.channel, Number: d.number, Port: d.config.Port}
	b, err := json.Marshal(request)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	raw, err := s.link.CallChecked(ctx, "debug_toolkit", b, false, current)
	var id rdpterminal.DebugIdentity
	if err != nil || rdplink.Decode(raw, &id) != nil || ctx.Err() != nil || !current() {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil && d.active() && proof.connected() {
		d.acceptIdentity(proof, id)
	}
}

// Caller holds d.mu. Only the generation-local copy of config is updated.
// A new instance, session or target requires a new DVC registration.
func (d *dvcDebugger) acceptIdentity(proof agentDebugProof, id rdpterminal.DebugIdentity) {
	if !d.config.AutoInfobaseID || !id.ValidFor(d.number, d.config.Port) || (id.Alias != "DefAlias" && !d.aliasSupported) {
		return
	}
	target, session := uuid.MustParse(id.TargetID), uuid.MustParse(id.SessionID)
	if prev := d.proof; prev != nil && (prev.terminal != proof.terminal || prev.launch != proof.launch || prev.kind != id.Type ||
		d.targetID != target || d.sessionID != session || d.config.InfobaseID != id.BaseID || d.client.alias != id.Alias) {
		return
	}
	proof.kind = id.Type
	d.proof, d.config.InfobaseID, d.client.alias = &proof, id.BaseID, id.Alias
	d.targetID, d.sessionID = target, session
}
