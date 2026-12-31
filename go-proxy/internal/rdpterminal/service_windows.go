package rdpterminal

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"

	"toolkit-proxy/internal/rdpfiles"
	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpreport"
	"toolkit-proxy/internal/rdpshot"
)

type Policy struct {
	Reports []rdpreport.Definition `json:"reports,omitempty"`
	rdplink.Access
	Launch rdplaunch.Config `json:"launch"`
	Allow  []string         `json:"allow"`
	Roots  rdplink.Roots    `json:"roots"`
}
type Service struct {
	form        formSession
	initial     Policy
	generation  atomic.Uint64
	screenEpoch atomic.Uint64
	access      rdplink.Access
	runtime     *runtime
	profile     *rdplink.Profile
	paused      *atomic.Bool
	caps        []string
	files       *rdpfiles.Store
	log         *rdpops.Ledger
}

func Open(p *rdplink.Profile, paused *atomic.Bool) (*Service, error) {
	var cfg Policy
	if p.PC || p.LoadPolicy(&cfg) != nil {
		return nil, rdplink.ErrDenied
	}
	caps, e := cfg.Access.Caps(cfg.Allow)
	if e != nil {
		return nil, e
	}
	if cfg.ConfirmedPair != "" {
		peer, err := p.Peer("pc")
		if err != nil || !cfg.Access.CheckRoots(peer, cfg.Roots) {
			return nil, rdplink.ErrDenied
		}
	}
	protected := []string{p.Dir, cfg.Launch.Toolkit.Path}
	if d := cfg.Launch.Debug; d != nil && d.Server.Path != "" {
		protected = append(protected, filepath.Dir(d.Server.Path))
	}
	for _, art := range cfg.Launch.Platforms {
		protected = append(protected, filepath.Dir(art.Path))
	}
	files, e := cfg.Roots.Open(protected...)
	if e != nil {
		return nil, e
	}
	db, e := rdpops.Open(p.Dir)
	if e != nil {
		files.Close()
		return nil, e
	}
	// Opening and migrating a profile share operations.lock. An installer
	// may have finished between the first read and our lock acquisition.
	var current Policy
	if p.LoadPolicy(&current) != nil || !reflect.DeepEqual(cfg, current) {
		db.Close()
		files.Close()
		return nil, rdplink.ErrDenied
	}
	launch := cfg.Launch
	launch.Installed = cfg.ConfirmedPair != ""
	return &Service{initial: cfg, access: cfg.Access, profile: p, paused: paused, caps: append(caps, "screenshot"), files: files, log: db, runtime: newRuntime(launch, db)}, nil
}

// InterruptScreens also invalidates a frame if the user resumes between two pulls.
func (s *Service) InterruptScreens() { s.screenEpoch.Add(1) }
func (s *Service) Close()            { s.form.close(); s.runtime.close(); s.files.Close(); s.log.Close() }
func (s *Service) Details(p *rdplink.Peer) string {
	state := fmt.Sprintf("ПК · SHA-256 %s\nПротокол %d", p.Fingerprint, rdplink.Version)
	rows, e := s.log.Pending(p.PairID())
	if e != nil {
		return state + "\nЖурнал недоступен"
	}
	if len(rows) == 0 {
		return state + "\nНет незавершённых запусков"
	}
	for _, row := range rows[:min(10, len(rows))] {
		state += fmt.Sprintf("\n%s · %s · %s", row.ID, row.Kind, row.State)
	}
	if len(rows) > 10 {
		state += "\nПоказаны 10 последних операций."
	}
	if len(rows) == 101 {
		state += "\nСписок сверки ограничен 101 последней незавершённой операцией."
	}
	return state + "\nДля записей unknown выберите в трее «Сверить операцию…»."
}

// Unknown lists only locally reviewable operations from the selected pair.
// Neither this method nor ConfirmReview is exposed through Serve.
func (s *Service) Unknown(peer *rdplink.Peer) ([]rdpops.Operation, error) {
	if !peer.Trusted() {
		return nil, rdplink.ErrDenied
	}
	rows, e := s.log.Pending(peer.PairID())
	if e != nil {
		return nil, e
	}
	return slices.DeleteFunc(rows, func(o rdpops.Operation) bool { return o.State != rdpops.Unknown || !rdpops.ValidID(o.ID) }), nil
}

// ConfirmReview accepts the exact snapshot the operator saw. Do not hold the
// runtime lock across UI, or accept a stale choice after a change of state.
func (s *Service) ConfirmReview(peer *rdplink.Peer, selected rdpops.Operation) error {
	if selected.State != rdpops.Unknown || !rdpops.ValidID(selected.ID) || !peer.Trusted() {
		return rdplink.ErrDenied
	}
	s.runtime.mu.Lock()
	defer s.runtime.mu.Unlock()
	owner := peer.PairID()
	now, e := s.log.Get(owner, selected.ID)
	if e != nil {
		return e
	}
	if now != selected {
		return rdpops.ErrConflict
	}
	j := s.runtime.jobs[owner+selected.ID]
	if j.process != nil && j.process.Status().State != "unknown" || j.task != nil && j.task.Status().State != "unknown" {
		return rdpops.ErrConflict
	}
	current, e := s.profile.Peer("pc")
	if e != nil || current.PairID() != owner {
		return rdplink.ErrDenied
	}
	return rdpops.Review(s.profile.Dir, owner, selected.ID)
}

func (s *Service) Serve(ctx context.Context, c net.Conn, peer *rdplink.Peer) error {
	return s.ServeWithReady(ctx, c, peer, nil)
}

// ServeWithReady signals the tray on the first authenticated status or
// command, after both sides have negotiated the same grant generation.
func (s *Service) ServeWithReady(ctx context.Context, c net.Conn, peer *rdplink.Peer, ready func()) error {
	if !s.access.Matches(peer) {
		return rdplink.ErrDenied
	}
	generation := s.generation.Add(1)
	// A standard profile can run programs without enabling the report catalog.
	// Do not keep its previous launch or stop grants after an owner edit.
	watchPolicy := s.access.Mode == "development" || slices.ContainsFunc(s.caps, func(m string) bool {
		switch m {
		case "list_tasks", "list_1c", "start_1c", "ensure_toolkit", "run_task", "list_processes", "stop_process":
			return true
		}
		return false
	})
	policyCurrent := func() bool { return !watchPolicy || s.samePolicy() }
	var stream rdpshot.Stream
	var epoch uint64
	defer stream.Close()
	return rdplink.Serve(ctx, c, s.access.Handshake(s.caps, false), func() string {
		if s.paused.Load() || !peer.Trusted() || generation != s.generation.Load() || !policyCurrent() {
			stream.Close()
			return "paused"
		}
		if ready != nil {
			ready()
			ready = nil
		}
		return "online"
	}, func(ctx context.Context, m string, b json.RawMessage) (json.RawMessage, error) {
		if ctx.Err() != nil || s.paused.Load() || !slices.Contains(s.caps, m) || !peer.Trusted() {
			return nil, rdplink.ErrDenied
		}
		owner := peer.PairID()
		live := func() bool {
			return ctx.Err() == nil && !s.paused.Load() && peer.Trusted() && generation == s.generation.Load()
		}
		if !live() {
			return nil, rdplink.ErrDenied
		}
		if rdplink.FormMethod(m) {
			epoch := s.screenEpoch.Load()
			return s.formAction(owner, m, b, func() bool { return live() && s.screenEpoch.Load() == epoch && policyCurrent() })
		}
		if m == "screenshot" {
			return s.screenshot(ctx, owner, &stream, b, &epoch, func() bool { return live() && policyCurrent() })
		}
		if m == "ensure_toolkit" {
			var action Action
			if rdplink.Decode(b, &action) != nil || action.Start == nil {
				return nil, rdplink.ErrDenied
			}
			if action.Start.Debug && (!slices.Contains(s.caps, "debug_toolkit") ||
				!s.access.WorkspaceEnabled() || !s.samePolicy()) {
				return nil, rdplink.ErrDenied
			}
		}
		if m == "task_status" || m == "stop_process" {
			var id string
			if m == "task_status" {
				if rdplink.Decode(b, &id) != nil {
					return nil, rdplink.ErrDenied
				}
			} else {
				var a Action
				if rdplink.Decode(b, &a) != nil {
					return nil, rdplink.ErrDenied
				}
				id = a.Stop
			}
			op, err := s.log.Get(owner, id)
			if err != nil || !slices.Contains(s.caps, op.Kind) {
				return nil, rdplink.ErrDenied
			}
			if rdplink.FormMethod(op.Kind) {
				if m != "task_status" || !s.samePolicy() {
					return nil, rdplink.ErrDenied
				}
				return json.Marshal(Report{Operation: op})
			}
			if rdpfiles.WorkMethod(op.Kind) {
				if m != "task_status" || !s.samePolicy() {
					return nil, rdplink.ErrDenied
				}
				return s.workStatus(owner, op)
			}
			if op.Kind == "run_report" {
				if m != "task_status" || !s.samePolicy() {
					return nil, rdplink.ErrDenied
				}
				return s.scenarioStatus(owner, op)
			}
		}
		switch m {
		case "debug_toolkit":
			if !s.access.WorkspaceEnabled() || !slices.Contains(s.caps, "ensure_toolkit") {
				return nil, rdplink.ErrDenied
			}
			return s.runtime.debugIdentity(ctx, owner, b, func() bool { return live() && s.samePolicy() })
		case "check_dbgs":
			if (len(b) != 0 && string(b) != "{}") || !s.access.WorkspaceEnabled() || !s.samePolicy() || !live() {
				return nil, rdplink.ErrDenied
			}
			result := s.runtime.cfg.DebugPreflight()
			if !live() || !s.samePolicy() {
				return nil, rdplink.ErrDenied
			}
			return json.Marshal(result)
		case "workspace_status", "find_files", "copy_file", "move_file", "archive_files":
			return s.work(ctx, owner, m, b, live)
		case "list_tasks":
			if len(b) > 0 && string(b) != "{}" {
				return nil, rdplink.ErrDenied
			}
			catalog, _, err := s.catalog()
			if err == rdpreport.ErrAction && live() {
				return json.Marshal("unsupported_action")
			}
			if err == rdpops.ErrConflict && live() {
				return json.Marshal("version_conflict")
			}
			if err != nil || !live() {
				return nil, rdplink.ErrDenied
			}
			return json.Marshal(catalog)
		case "run_report":
			return s.scenario(ctx, owner, b, live)
		case "list", "read", "upload", "download":
			req, _, e := rdpfiles.Inspect(b)
			if e != nil || req.Op != m || req.ID != "" && !rdpops.ValidID(req.ID) {
				return nil, rdplink.ErrDenied
			}
			guarded := rdpfiles.WithGuard(ctx, func() bool { return live() && policyCurrent() })
			return s.files.Handle(guarded, owner, b)
		}
		// Recheck after resolving a registration or staging a built-in report,
		// immediately before starting or signalling a child.
		raw, e := s.runtime.handle(ctx, owner, m, b, func() bool { return live() && policyCurrent() })
		if !live() || !policyCurrent() {
			return nil, rdplink.ErrDenied
		}
		if m == "list_processes" && e == nil {
			var rows []Report
			if rdplink.Decode(raw, &rows) != nil {
				return nil, rdplink.ErrDenied
			}
			return json.Marshal(slices.DeleteFunc(rows, func(r Report) bool { return !slices.Contains(s.caps, r.Operation.Kind) }))
		}
		return raw, e
	})
}
