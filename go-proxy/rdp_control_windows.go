package main

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"toolkit-proxy/internal/rdpfiles"
	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpproject"
	"toolkit-proxy/internal/rdptasks"
	"toolkit-proxy/internal/rdpterminal"
)

func (t *agentTerminal) discover(ctx context.Context, s *agentSession) (rdplaunch.Catalog, error) {
	var c rdplaunch.Catalog
	if t.current(s.link.ID(), "list_1c") != s {
		return c, rdplink.ErrDenied
	}
	data, e := s.link.Call(ctx, "list_1c", nil, false)
	if e != nil || rdplink.Decode(data, &c) != nil || t.current(s.link.ID(), "list_1c") != s {
		return c, rdplink.ErrDenied
	}
	return c, nil
}
func (t *agentTerminal) resolve(ctx context.Context, s *agentSession, method string, a agentArgs, chosen *ownerSelection) (rdplaunch.Request, string, error) {
	var zero rdplaunch.Request
	cfg := t.options()
	var registry rdpproject.Registry
	var e error
	branch := ""
	if chosen != nil {
		registry, e = chosen.read(a)
		if e != nil {
			return zero, "", e
		}
		a.Database = chosen.record
		if method == "ensure_toolkit" {
			db, err := registry.Select(chosen.record, "")
			if err != nil || db.Toolkit.Mode != "dvc" || db.Toolkit.Terminal != t.name {
				return zero, "", rdpproject.ErrRoute
			}
			chosen.channel = db.Toolkit.Channel
			if chosen.channel == "" || a.Channel != "" && a.Channel != chosen.channel {
				return zero, "", rdpproject.ErrRoute
			}
			a.Channel = chosen.channel
		}
	} else if a.Project != "" {
		dir := cfg.Projects[a.Project]
		if dir == "" {
			return zero, "", rdpproject.ErrUnavailable
		}
		registry, e = rdpproject.Read(dir)
		if e != nil {
			return zero, "", e
		}
		if a.Database == "" {
			branch = rdpproject.Branch(dir)
		}
	}
	c, e := t.discover(ctx, s)
	if e != nil {
		return zero, "", e
	}
	selection := rdpproject.Selection{Terminal: t.name, Database: a.Database, Branch: branch, Registration: a.Registration, Version: a.Version, Client: a.Client, Mode: a.Mode, Channel: a.Channel, Ensure: method == "ensure_toolkit", Windows: cfg.WindowsLogin, SecretNames: cfg.SecretNames}
	if chosen != nil {
		projectClient(&selection, c)
	}
	q, v, e := registry.Resolve(selection, c)
	if e != nil {
		return zero, "", e
	}
	if chosen != nil {
		if e := t.matchProject(s, chosen, registry, c, q); e != nil {
			return zero, "", e
		}
	}
	return q, v, nil
}

func selectedLogin(user string) string {
	if user == "" {
		return ""
	}
	return rdplink.Fingerprint([]byte(user))
}

func (t *agentTerminal) control(ctx context.Context, s *agentSession, m string, a agentArgs) object {
	switch m {
	case "list_1c":
		c, e := t.discover(ctx, s)
		if e != nil {
			return failure("catalog_unavailable")
		}
		for i := range c.Databases {
			c.Databases[i].Location = ""
		}
		return object{"success": true, "data": c}
	case "list_processes":
		raw, e := s.link.Call(ctx, m, nil, false)
		var list []rdpterminal.Report
		if e != nil || rdplink.Decode(raw, &list) != nil || t.current(a.Session, m) != s {
			return failure("agent_unavailable")
		}
		list = slices.DeleteFunc(list, func(r rdpterminal.Report) bool { return t.current(a.Session, r.Operation.Kind) != s })
		return object{"success": true, "data": list}
	}
	action := rdpterminal.Action{ID: a.ID}
	owner := t.peer.PairID()
	job := agentJob{session: a.Session}
	var fp, target string
	var preparation rdpfiles.Preparation
	switch m {
	case "copy_file", "move_file", "archive_files":
		preparation = rdpfiles.Preparation{ID: a.ID, Target: a.Target, Files: a.Files}
		if !preparation.Valid(m) {
			return failure("invalid_params")
		}
		target = rdpops.Hash(owner, "prepare", strings.ToLower(a.Target))
		fp = preparation.Fingerprint()
	case "start_1c", "ensure_toolkit":
		if strings.HasPrefix(a.Project, harnessPrefix) {
			p, err := t.launchProject(a)
			if err != nil {
				return failure(err.Error())
			}
			job.selection = p
		}
		if a.Debug && (m != "ensure_toolkit" || a.Project == "" || (a.Database == "" && job.selection == nil) ||
			t.current(a.Session, "debug_toolkit") != s || !t.options().Access.AllowsDebug(s.link)) {
			return failure("not_allowed")
		}
		q, version, e := t.resolve(ctx, s, m, a, job.selection)
		if e != nil {
			return failure(e.Error())
		}
		if q.Channel != "" && !validChannel.MatchString(q.Channel) {
			return failure("invalid_channel")
		}
		job.channel, job.target = q.Channel, q.Target
		job.loginHash = selectedLogin(q.User)
		if q.Channel != "" {
			job.ready = "unverified"
		}
		if a.Debug {
			if q.Auth != "password" || q.User == "" {
				return failure("authentication_unavailable")
			}
			q.Debug = true
			job.debug = true
			version = rdpops.Hash(version, "debug_toolkit")
		}
		action.Start = &q
		action.SelectVersion = version
		projectKey := a.Project
		if p := job.selection; p != nil {
			// A renewed local reference must not create a second launch.
			projectKey = rdpops.Hash("harness", p.dir, p.record)
		}
		fp = rdpops.Hash(m, projectKey, version, a.Registration)
		target = rdpops.Hash(owner, "base", q.Target, q.Mode)
	case "run_task":
		if a.Task != "demo_bat" && a.Task != "demo_powershell" {
			return failure("unknown_task")
		}
		action.Task = &rdptasks.Request{Name: a.Task, Count: a.Count}
		target = rdpops.Hash(owner, m, a.Task)
		fp = rdpops.Hash(m, a.Task, strconv.Itoa(a.Count))
	case "stop_process":
		if !rdpops.ValidID(a.LaunchID) || !slices.Contains(t.caps, "run_task") {
			return failure("not_allowed")
		}
		original, e := t.hub.ledger.Get(owner, a.LaunchID)
		if e != nil || original.Kind != "run_task" {
			return failure("not_owned")
		}
		action.Stop = a.LaunchID
		target = rdpops.Hash(owner, m, a.LaunchID)
		fp = target
	default:
		return failure("not_allowed")
	}
	op, fresh, e := t.hub.ledger.Reserve(owner, a.ID, m, target, fp)
	if e != nil {
		return failure(e.Error())
	}
	if !fresh {
		if rdpfiles.WorkMethod(m) {
			if !t.accessNow(ctx, s, m) {
				return failure("not_allowed")
			}
			return t.refresh(ctx, s, op)
		}
		if m == "ensure_toolkit" {
			// Reserve matched the original owner, target and selection. Recover
			// only the probe context, never send a second start to the terminal.
			return t.refreshStatus(ctx, s, op, true, &job)
		}
		return t.output(op)
	}
	if t.current(a.Session, m) != s {
		return t.finishAction(op, job, rdpops.Rejected, "stale_session")
	}
	if job.channel != "" {
		_, _, state := t.route(s, job)
		if state != "absent" {
			job.ready = state
			if state == "ready_for_probe" && !a.Debug {
				job.ready = t.probe(ctx, s, &job)
				if job.ready == "ready" {
					return t.finishAction(op, job, rdpops.Succeeded, "")
				}
			}
			return t.finishAction(op, job, rdpops.Rejected, "channel_not_available")
		}
	}
	if ctx.Err() != nil || t.current(a.Session, m) != s {
		return t.finishAction(op, job, rdpops.Rejected, "cancelled_before_issue")
	}
	t.mu.Lock()
	job.busy = true
	t.jobs[op.ID] = job
	t.mu.Unlock()
	// No secret crosses into MCP or durable state. The original owner can
	// retrieve a late result without the lifetime of the HTTP request.
	t.hub.wg.Go(func() {
		job.busy = false
		if t.current(a.Session, m) != s {
			t.finishAction(op, job, rdpops.Rejected, "stale_session")
			return
		}
		if job.channel != "" {
			if _, _, state := t.route(s, job); state != "absent" {
				job.ready = state
				t.finishAction(op, job, rdpops.Rejected, "channel_changed")
				return
			}
		}
		var request any = action
		if rdpfiles.WorkMethod(m) {
			request = preparation
		}
		payload, e := json.Marshal(request)
		if e != nil {
			t.finishAction(op, job, rdpops.Rejected, "invalid_action")
			return
		}
		data, e := s.link.CallChecked(t.hub.ctx, m, payload, false, func() bool {
			if t.current(a.Session, m) != s {
				return false
			}
			if p := job.selection; p != nil {
				if _, err := p.read(a); err != nil {
					return false
				}
			}
			if job.channel != "" {
				_, _, state := t.route(s, job)
				return state == "absent"
			}
			return true
		})
		clear(payload)
		if e == rdplink.ErrSkipped || e == rdplink.ErrFull {
			t.finishAction(op, job, rdpops.Rejected, "not_issued")
			return
		}
		var report rdpterminal.Report
		if e != nil || rdplink.Decode(data, &report) != nil || !matchesReport(report, op) {
			t.finishAction(op, job, rdpops.Unknown, "check_terminal")
			return
		}
		if rdpfiles.WorkMethod(m) {
			t.finishWork(op, job, report)
			return
		}
		job.result = report
		t.finishAction(op, job, report.Operation.State, "")
	})
	return t.output(op)
}

func (t *agentTerminal) finishWork(op rdpops.Operation, job agentJob, r rdpterminal.Report) object {
	if v := r.Prepared; v != nil && v.Valid(op.Kind) && r.Process == nil && r.Task == nil && r.Scenario == nil &&
		(r.Operation.State == rdpops.Succeeded && v.Reason == "" || r.Operation.State == rdpops.Failed && v.Reason != "") {
		if saved, e := t.hub.ledger.CompleteWork(t.peer.PairID(), op, *v); e == nil {
			return t.finishAction(saved, job, saved.State, "")
		}
	}
	return t.finishAction(op, job, rdpops.Unknown, "check_terminal")
}

func matchesReport(v rdpterminal.Report, op rdpops.Operation) bool {
	if v.Operation.ID != op.ID || v.Operation.Kind != op.Kind {
		return false
	}
	switch v.Operation.State {
	case rdpops.Running, rdpops.Unknown, rdpops.Succeeded, rdpops.Failed, rdpops.Rejected, rdpops.Waiting, rdpops.Reviewed:
		return true
	}
	return false
}
func (t *agentTerminal) finishAction(op rdpops.Operation, job agentJob, state rdpops.State, code string) object {
	job.code = code
	t.mu.Lock()
	var v rdpops.Operation
	var e error
	if r, ok := job.result.(rdpterminal.Report); ok && op.Kind == "run_task" && r.Task != nil &&
		(state == rdpops.Succeeded || state == rdpops.Failed) {
		v, e = t.hub.ledger.CompleteTask(t.peer.PairID(), op, state, *r.Task)
	} else {
		v, e = t.hub.ledger.Update(t.peer.PairID(), op.ID, state)
	}
	if e != nil {
		job.code = "journal_unavailable"
		job.result = nil
		job.generation = ""
		v = op
		v.State = rdpops.Unknown
	}
	t.jobs[op.ID] = job
	t.mu.Unlock()
	return t.output(v)
}
func (t *agentTerminal) refresh(ctx context.Context, s *agentSession, op rdpops.Operation) object {
	return t.refreshStatus(ctx, s, op, true, nil)
}
func (t *agentTerminal) refreshStatus(ctx context.Context, s *agentSession, op rdpops.Operation, probe bool, replay *agentJob) object {
	t.mu.Lock()
	job := t.jobs[op.ID]
	// The poller and an explicit wait can both read the same pending row
	// before one of them commits the final receipt under this lock.
	if !op.Final() && !job.busy && (op.Kind == "run_task" || op.Kind == "start_1c" || op.Kind == "ensure_toolkit") {
		current, err := t.hub.ledger.Get(t.peer.PairID(), op.ID)
		if err != nil {
			t.mu.Unlock()
			return failure(err.Error())
		}
		op = current
	}
	if op.Final() || op.State == rdpops.Starting || job.busy {
		t.mu.Unlock()
		out := t.output(op)
		if job.busy {
			// Cached process details are not a fresh observation of a window.
			out["verified"] = false
		}
		if op.Kind == "ensure_toolkit" && (job.busy || job.session != s.link.ID()) {
			out["toolkit"] = "unverified"
			out["verified"] = false
		}
		return out
	}
	held := job
	held.busy = true
	t.jobs[op.ID] = held
	t.mu.Unlock()
	b, _ := json.Marshal(op.ID)
	raw, e := s.link.CallChecked(ctx, "task_status", b, false, func() bool { return t.current(s.link.ID(), op.Kind) == s })
	var report rdpterminal.Report
	if e != nil || rdplink.Decode(raw, &report) != nil || !matchesReport(report, op) || t.current(s.link.ID(), "task_status") != s {
		// Invalidate the stored proof too, including for status without a session.
		job.generation = ""
		t.mu.Lock()
		t.jobs[op.ID] = job
		t.mu.Unlock()
		out := t.output(op)
		out["verified"] = false
		if op.Kind == "ensure_toolkit" {
			out["toolkit"] = "unverified"
		}
		return out
	}
	if rdplink.FormMethod(op.Kind) {
		// Reconcile a receipt only. Never return extra fields supplied by the peer.
		if report.Operation.State == rdpops.Succeeded || report.Operation.State == rdpops.Rejected || report.Operation.State == rdpops.Reviewed {
			return t.finishAction(op, job, report.Operation.State, "")
		}
		return t.finishAction(op, job, rdpops.Unknown, "check_terminal")
	}
	if replay != nil {
		// The journal stores a fingerprint, not the database, login or session.
		// Only a matching receipt from this connection can restore the link.
		job = *replay
	}
	if rdpfiles.WorkMethod(op.Kind) {
		return t.finishWork(op, job, report)
	}
	if op.Kind == "run_report" {
		if !t.saveScenario(op, report) {
			return t.finishAction(op, job, rdpops.Unknown, "check_terminal")
		}
	} else {
		job.result = report
	}
	if job.channel != "" && (probe || report.Operation.State != rdpops.Running) {
		job.ready = "unverified"
		if probe && report.Operation.State == rdpops.Running && report.Process != nil && !report.Process.Dialog && report.Process.State == "running" && job.session == s.link.ID() &&
			(!job.debug || report.Process.Debug == "ready" && t.current(s.link.ID(), "debug_toolkit") == s) {
			job.ready = t.probe(ctx, s, &job)
			if op.Kind == "ensure_toolkit" && job.debug && job.ready == "ready" {
				t.bindDebug(ctx, s, op.ID, job)
			}
		}
	}
	return t.finishAction(op, job, report.Operation.State, "")
}

// Delegation is specific to one database, principal, DVC binding and
// registered target. Possession of an agent token grants no other query.
type agentProbe struct {
	LoginHash string `json:"login_sha256,omitempty"`
	Target    string `json:"target"`
	Database  string `json:"database_id"`
	Binding   string `json:"binding_id"`
	Principal string `json:"principal_id"`
}

func (t *agentTerminal) route(s *agentSession, j agentJob) (*dvcRoute, string, string) {
	h := t.hub.dvc
	if h == nil || s.tag == (pluginTag{}) || j.session != s.link.ID() || !validChannel.MatchString(j.channel) {
		return nil, "", "unverified"
	}
	key := strings.ToLower(j.channel)
	if h.registry != nil {
		h.registry.mu.Lock()
		defer h.registry.mu.Unlock()
	}
	h.router.Lock()
	defer h.router.Unlock()
	r := h.routes[key]
	if h.removed[key] || h.owners.localActive(j.channel) {
		return nil, "", "conflict"
	}
	expected, allowed := t.options().Probes[j.channel]
	if p := j.selection; p != nil {
		if p.session != j.session || p.channel != j.channel ||
			p.grant.Target != j.target || p.grant.LoginHash != j.loginHash {
			return nil, "", "no_delegation"
		}
		if p.route != nil && (r != p.route || p.location == "" || p.grant.LoginHash == "") {
			return nil, "", "conflict"
		}
		expected, allowed = p.grant, p.route != nil
	}
	if allowed && (expected.Target != j.target || expected.LoginHash != j.loginHash) {
		return nil, "", "conflict"
	}
	if r == nil {
		if h.conflict(j.channel) {
			return nil, "", "conflict"
		}
		return nil, "", "absent"
	}
	if !allowed {
		return nil, "", "no_delegation"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resetting || r.name != j.channel || r.db != expected.Database || r.principal != expected.Principal || r.binding != expected.Binding || !r.credentialValid() {
		return nil, "", "conflict"
	}
	if r.active == nil {
		return nil, "", "absent"
	}
	if r.active.plugin != s.tag {
		return nil, "", "wrong_connection"
	}
	if p := j.selection; p != nil && (p.location != r.active.location) {
		return nil, "", "conflict"
	}
	if !r.ready {
		return r, r.active.generation(), "connected"
	}
	return r, r.active.generation(), "ready_for_probe"
}
func (j agentJob) projectCurrent() bool {
	if p := j.selection; p != nil {
		_, err := p.read(agentArgs{Session: j.session, Project: p.handle})
		return err == nil
	}
	return true
}

func (t *agentTerminal) probe(ctx context.Context, s *agentSession, job *agentJob) string {
	// The first form may finish its own DVC binding after the launch.
	// Adopt it only once, on this job, after the same checks as on replay.
	if p := job.selection; p != nil && p.route == nil && t.hub.dvc != nil && t.hub.dvc.monitor != nil {
		next := *p
		route, grant, err := t.hub.dvc.monitor.selectedChannel(t, s, p)
		if err != nil {
			return "conflict"
		}
		if route != nil {
			next.route, next.grant = route, grant
			job.selection = &next
		}
	}
	j := *job
	if t.current(j.session, "ensure_toolkit") != s || !j.projectCurrent() {
		return "unverified"
	}
	route, generation, state := t.route(s, j)
	if state != "ready_for_probe" {
		return state
	}
	verify, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	v := route.invokeOn(verify, "execute_query", object{"query": "ВЫБРАТЬ 42 КАК Ответ"}, generation)
	// The channel may momentarily be waiting for READY after the response.
	current, after, state := t.route(s, j)
	if t.current(j.session, "ensure_toolkit") != s || current != route || after != generation || (state != "ready_for_probe" && state != "connected") || !j.projectCurrent() {
		return "unverified"
	}
	if !validProbeResult(v) {
		return "read_failed"
	}
	job.generation = generation
	return "ready"
}
func (t *agentTerminal) readiness(job agentJob) string {
	if job.ready != "ready" {
		return job.ready
	}
	if job.busy || job.generation == "" {
		return "unverified"
	}
	if p := job.selection; p != nil {
		if _, err := p.read(agentArgs{Session: job.session, Project: p.handle}); err != nil {
			return "unverified"
		}
	}
	s := t.current(job.session, "ensure_toolkit")
	if s == nil {
		return "unverified"
	}
	_, g, state := t.route(s, job)
	if g != job.generation || (state != "connected" && state != "ready_for_probe") {
		return "unverified"
	}
	return "ready"
}
func validProbeResult(v object) bool {
	if v["success"] != true {
		return false
	}
	data, e := json.Marshal(v["data"])
	if e != nil {
		return false
	}
	var rows []map[string]json.RawMessage
	if json.Unmarshal(data, &rows) != nil || len(rows) != 1 || len(rows[0]) != 1 {
		return false
	}
	answer := string(rows[0]["Ответ"])
	return answer == "42" || answer == "\"42\""
}
