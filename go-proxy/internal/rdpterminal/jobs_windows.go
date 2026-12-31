package rdpterminal

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"time"

	"toolkit-proxy/internal/rdpfiles"
	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpreport"
	"toolkit-proxy/internal/rdptasks"
)

type Action struct {
	ID            string             `json:"id"`
	SelectVersion string             `json:"selection,omitempty"`
	Start         *rdplaunch.Request `json:"start,omitempty"`
	Task          *rdptasks.Request  `json:"task,omitempty"`
	Stop          string             `json:"stop,omitempty"`
}
type Report struct {
	Prepared  *rdpfiles.Prepared `json:"prepared,omitempty"`
	Scenario  *rdpreport.Result  `json:"scenario,omitempty"`
	Operation rdpops.Operation   `json:"operation"`
	Process   *rdplaunch.Status  `json:"process,omitempty"`
	Task      *rdptasks.Status   `json:"task,omitempty"`
}
type process interface {
	Status() rdplaunch.Status
	Close() error
}
type job struct {
	owner, id    string
	debugChannel string
	process      process
	task         *rdptasks.Task
}
type runtime struct {
	log   *rdpops.Ledger
	cfg   rdplaunch.Config
	start func(context.Context, rdplaunch.Config, rdplaunch.Request) (process, error)
	mu    sync.Mutex
	jobs  map[string]job
	stop  chan struct{}
	done  chan struct{}
}

func newRuntime(cfg rdplaunch.Config, log *rdpops.Ledger) *runtime {
	r := &runtime{cfg: cfg, log: log, jobs: map[string]job{}, stop: make(chan struct{}), done: make(chan struct{})}
	r.start = func(ctx context.Context, cfg rdplaunch.Config, q rdplaunch.Request) (process, error) {
		return rdplaunch.Start(ctx, cfg, q)
	}
	go r.watch()
	return r
}
func (r *runtime) watch() {
	defer close(r.done)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-tick.C:
			r.mu.Lock()
			for key, j := range r.jobs {
				op, e := r.log.Get(j.owner, j.id)
				if e == nil && !op.Final() {
					r.snapshot(op, j)
				}
				if e == rdpops.ErrNotFound || op.Final() && time.Since(time.UnixMilli(op.Updated)) > 10*time.Minute {
					if j.process != nil {
						j.process.Close()
					}
					delete(r.jobs, key)
				}
			}
			r.mu.Unlock()
		}
	}
}
func (r *runtime) close() {
	close(r.stop)
	<-r.done
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, j := range r.jobs {
		// Check once before releasing the handle. A process may have exited
		// since the last tick. Losing a still-live handle proves no outcome.
		if op, e := r.log.Get(j.owner, j.id); e == nil && !op.Final() {
			if !r.snapshot(op, j).Operation.Final() {
				r.log.Update(j.owner, j.id, rdpops.Unknown)
			}
		}
		if j.process != nil {
			j.process.Close()
		}
	}
}

func (r *runtime) snapshot(op rdpops.Operation, j job) Report {
	result := Report{Operation: op}
	state := op.State
	switch {
	case j.process != nil:
		st := j.process.Status()
		result.Process = &st
		switch st.State {
		case "running":
			state = rdpops.Running
			if st.Dialog {
				state = rdpops.Waiting
			}
		case "exited":
			state = rdpops.Failed
			if st.ExitCode != nil && *st.ExitCode == 0 && (st.Debug == "" || st.Debug == "stopped") {
				state = rdpops.Succeeded
			}
		default:
			state = rdpops.Unknown
		}
	case j.task != nil:
		st := j.task.Status()
		result.Task = &st
		switch st.State {
		case "running", "stopping":
			state = rdpops.Running
		case "succeeded":
			state = rdpops.Succeeded
		case "failed", "timed_out", "stopped":
			state = rdpops.Failed
		default:
			state = rdpops.Unknown
		}
	}
	if !op.Final() && state != op.State {
		var v rdpops.Operation
		var e error
		if result.Task != nil && (state == rdpops.Succeeded || state == rdpops.Failed) {
			v, e = r.log.CompleteTask(j.owner, op, state, *result.Task)
		} else {
			v, e = r.log.Update(j.owner, j.id, state)
		}
		if e == nil {
			result.Operation = v
		} else {
			result.Operation.State = rdpops.Unknown
			result.Task = nil
		}
	}
	return result
}
func (a Action) identity(m string) (string, string, error) {
	if !rdpops.ValidID(a.ID) {
		return "", "", rdplink.ErrDenied
	}
	switch m {
	case "start_1c", "ensure_toolkit":
		q := a.Start
		if q == nil || a.Task != nil || a.Stop != "" || len(a.SelectVersion) != 64 ||
			(m == "ensure_toolkit" && (q.Toolkit != "dvc" || q.Mode != "enterprise")) ||
			(m == "start_1c" && (q.Toolkit != "" || q.Debug)) {
			break
		}
		// A second registration or another account cannot bypass an outstanding
		// launch on this same test database. Passwords are never fingerprinted.
		fp := rdpops.Hash(m, a.SelectVersion, q.ID, q.Target, q.Client, q.Version, q.Mode, q.Toolkit, q.Channel, q.Auth, q.User)
		if q.Image != "" {
			fp = rdpops.Hash(fp, q.Image)
		}
		if q.Debug {
			fp = rdpops.Hash(fp, "debug_toolkit")
		}
		return rdpops.Hash("1c", q.Target, q.Mode), fp, nil
	case "run_task":
		if a.Task == nil || a.Start != nil || a.Stop != "" || a.SelectVersion != "" {
			break
		}
		return rdpops.Hash("report", a.Task.Name), rdpops.Hash(a.Task.Name, strconv.Itoa(a.Task.Count)), nil
	case "stop_process":
		if rdpops.ValidID(a.Stop) && a.Start == nil && a.Task == nil && a.SelectVersion == "" {
			return rdpops.Hash("stop", a.Stop), rdpops.Hash(a.Stop), nil
		}
	}
	return "", "", rdplink.ErrDenied
}
func (r *runtime) handle(ctx context.Context, owner, m string, b json.RawMessage, live func() bool) (json.RawMessage, error) {
	switch m {
	case "list_1c":
		if len(b) > 0 && string(b) != "{}" {
			return nil, rdplink.ErrDenied
		}
		catalog, e := rdplaunch.Discover(r.cfg)
		if e != nil {
			return nil, e
		}
		return json.Marshal(catalog)
	case "task_status", "list_processes":
		r.mu.Lock()
		defer r.mu.Unlock()
		if m == "list_processes" {
			processes := []Report{}
			for _, j := range r.jobs {
				if j.owner != owner {
					continue
				}
				op, e := r.log.Get(owner, j.id)
				if e != nil || op.Final() {
					continue
				}
				v := r.snapshot(op, j)
				if !v.Operation.Final() {
					processes = append(processes, v)
				}
			}
			return json.Marshal(processes)
		}
		var id string
		if rdplink.Decode(b, &id) != nil || !rdpops.ValidID(id) {
			return nil, rdplink.ErrDenied
		}
		op, e := r.log.Get(owner, id)
		if e != nil {
			return nil, e
		}
		return json.Marshal(r.receipt(owner, op))
	}
	var a Action
	if rdplink.Decode(b, &a) != nil {
		return nil, rdplink.ErrDenied
	}
	target, fp, e := a.identity(m)
	if e != nil {
		return nil, e
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	op, fresh, e := r.log.Reserve(owner, a.ID, m, target, fp)
	if e != nil {
		return nil, e
	}
	if !fresh {
		return json.Marshal(r.receipt(owner, op))
	}
	state := rdpops.Rejected
	var refused *rdptasks.Status
	if live() && len(r.jobs) < 128 {
		switch m {
		case "start_1c", "ensure_toolkit":
			cfg := r.cfg
			cfg.Guard = live
			p, e := r.start(ctx, cfg, *a.Start)
			if e == nil {
				state = rdpops.Running
				j := job{owner: owner, id: a.ID, process: p}
				if m == "ensure_toolkit" && a.Start.Debug {
					j.debugChannel = a.Start.Channel
				}
				r.jobs[owner+a.ID] = j
			}
		case "run_task":
			task, e := rdptasks.StartChecked(ctx, *a.Task, live)
			if e == nil {
				state = rdpops.Running
				r.jobs[owner+a.ID] = job{owner: owner, id: a.ID, task: task}
			} else {
				// Return only fixed, public codes. A pre-start refusal has no PID
				// or exit code and must not allocate a process slot.
				switch e {
				case rdptasks.ErrStage, rdptasks.ErrStart, rdptasks.ErrPolicy, rdptasks.ErrDenied:
					refused = &rdptasks.Status{State: string(rdpops.Rejected), Reason: e.Error()}
				}
			}
		case "stop_process":
			// Cooperative stop is available only for one of our two reports, never
			// for an arbitrary PID, a user process or a 1C session with unsaved data.
			launch, err := r.log.Get(owner, a.Stop)
			if j := r.jobs[owner+a.Stop]; err == nil && launch.Kind == "run_task" && launch.State == rdpops.Running &&
				j.task != nil && j.owner == owner && j.id == a.Stop && ctx.Err() == nil && live() && j.task.Stop() == nil {
				select {
				case <-j.task.Done():
					// Persist the child outcome before acknowledging the stop.
					// A disconnect may prevent any further status request.
					receipt := r.snapshot(launch, j)
					if !receipt.Operation.Final() || receipt.Task == nil {
						state = rdpops.Unknown
					} else if receipt.Task.State == "stopped" {
						state = rdpops.Succeeded
					} else {
						state = rdpops.Failed
					}
				case <-time.After(4 * time.Second):
					state = rdpops.Unknown
				}
			}
		}
	}
	op, e = r.log.Update(owner, a.ID, state)
	if e != nil {
		return nil, e
	}
	report := r.snapshot(op, r.jobs[owner+a.ID])
	if refused != nil {
		report.Task = refused
	}
	return json.Marshal(report)
}

func (r *runtime) receipt(owner string, op rdpops.Operation) Report {
	j := r.jobs[owner+op.ID]
	if j.task == nil && op.Kind == "run_task" && op.Final() {
		if v, ok := r.log.TaskReceipt(owner, op); ok {
			return Report{Operation: op, Task: &v}
		}
	}
	return r.snapshot(op, j)
}
