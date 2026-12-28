package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"toolkit-proxy/internal/rdpfiles"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
)

type agentOptions struct {
	rdplink.Access
	WindowsLogin bool                  `json:"windows_login,omitempty"`
	SecretNames  []string              `json:"secret_names,omitempty"`
	Probes       map[string]agentProbe `json:"probes,omitempty"`
	Allow        []string              `json:"allow"`
	Roots        rdplink.Roots         `json:"roots"`
	Projects     map[string]string     `json:"projects,omitempty"`
}

type agentHub struct {
	profile   *rdplink.Profile
	ledger    *rdpops.Ledger
	cfg       settings
	dvc       *dvcHub
	terminals map[string]*agentTerminal
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	life      sync.RWMutex
	observe   func(string, string, string, string, time.Duration)
}

type agentSession struct {
	tag  pluginTag
	link *rdplink.Link
}
type agentTerminal struct {
	hub      *agentHub
	name     string
	peer     *rdplink.Peer
	caps     []string
	files    *rdpfiles.Store
	handler  http.Handler
	mu       sync.Mutex
	sessions map[string]*agentSession
	jobs     map[string]agentJob
}
type agentJob struct {
	debug      bool
	generation string
	loginHash  string
	channel    string
	target     string
	session    string
	ready      string
	result     any
	busy       bool
	file       rdpfiles.Result
	code       string
}

func openAgents(ctx context.Context, cfg settings, dvc *dvcHub) (*agentHub, error) {
	p, e := rdplink.OpenProfile(true, false)
	if e != nil {
		return nil, errors.New("RDP PC identity unavailable")
	}
	return agentsWithProfile(ctx, cfg, dvc, p)
}
func agentsWithProfile(ctx context.Context, cfg settings, dvc *dvcHub, p *rdplink.Profile) (*agentHub, error) {
	if !cfg.RDP || !p.PC || len(cfg.AgentTerminals) == 0 || len(cfg.AgentTerminals) > 32 {
		return nil, rdplink.ErrDenied
	}
	ledger, e := rdpops.Open(p.Dir)
	if e != nil {
		return nil, e
	}
	run, cancel := context.WithCancel(ctx)
	h := &agentHub{profile: p, ledger: ledger, cfg: cfg, dvc: dvc, ctx: run, cancel: cancel, terminals: map[string]*agentTerminal{}}
	seen := map[string]bool{}
	for name, opt := range cfg.AgentTerminals {
		peer, e := p.Peer(name)
		if e != nil || seen[peer.Fingerprint] || seen[strings.ToLower(name)] {
			h.close()
			return nil, errors.New("untrusted or duplicate RDP terminal")
		}
		seen[peer.Fingerprint] = true
		seen[strings.ToLower(name)] = true
		caps, e := opt.Access.Caps(opt.Allow)
		if e != nil {
			h.close()
			return nil, e
		}
		if (slices.Contains(caps, "start_1c") || slices.Contains(caps, "ensure_toolkit")) && !slices.Contains(caps, "list_1c") {
			h.close()
			return nil, errors.New("RDP launch requires list_1c")
		}
		for name, probe := range opt.Probes {
			if !validChannel.MatchString(name) || !databaseID.MatchString(probe.Database) || !dvcUUID(probe.Binding) || !dvcUUID(probe.Principal) || !databaseID.MatchString(probe.Target) || probe.LoginHash != "" && !databaseID.MatchString(probe.LoginHash) {
				h.close()
				return nil, errors.New("invalid RDP probe binding")
			}
		}
		protected := []string{p.Dir}
		for _, path := range []string{cfg.configPath, cfg.journal} {
			if path != "" {
				abs, err := filepath.Abs(path)
				if err != nil {
					h.close()
					return nil, rdplink.ErrDenied
				}
				protected = append(protected, abs)
			}
		}
		for id, dir := range opt.Projects {
			if !rdplink.ValidName.MatchString(id) || !filepath.IsAbs(dir) || len(filepath.VolumeName(dir)) != 2 {
				h.close()
				return nil, errors.New("invalid project reference")
			}
			protected = append(protected, filepath.Join(dir, ".v8-project.json"))
		}
		files, e := opt.Roots.Open(protected...)
		if e != nil {
			h.close()
			return nil, e
		}
		t := &agentTerminal{hub: h, name: name, peer: peer, caps: append(caps, "screenshot"), files: files, sessions: map[string]*agentSession{}, jobs: map[string]agentJob{}}
		t.handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return t.server() }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
		h.terminals[name] = t
	}
	h.wg.Go(h.reconcile)
	return h, nil
}
func (h *agentHub) close() {
	h.cancel()
	h.life.Lock()
	defer h.life.Unlock()
	h.wg.Wait()
	for _, t := range h.terminals {
		t.files.Close()
	}
	h.ledger.Close()
}
func (t *agentTerminal) authorized() bool {
	if t.hub.ctx.Err() != nil || !t.peer.Trusted() {
		return false
	}
	cfg := &t.hub.cfg
	if cfg.configPath != "" {
		data, e := os.ReadFile(cfg.configPath)
		if e != nil || digest(data) != cfg.configDigest {
			return false
		}
	}
	return true
}
func (h *agentHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	t := h.terminals[q.Get("terminal")]
	if r.URL.Path != "/mcp/rdp" || err != nil || len(q) != 1 || len(q["terminal"]) != 1 || t == nil || len(r.Header.Values("Authorization")) != 1 ||
		subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+t.peer.Token)) != 1 || !t.authorized() {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	t.handler.ServeHTTP(w, r)
}
func (h *agentHub) accept(ctx context.Context, c net.Conn, tag pluginTag) {
	if tag == (pluginTag{}) {
		return
	}
	peers := make([]*rdplink.Peer, 0, len(h.terminals))
	for _, t := range h.terminals {
		if t.authorized() {
			peers = append(peers, t.peer)
		}
	}
	secure, peer, e := h.profile.AcceptTLS(ctx, c, peers)
	if e != nil {
		return
	}
	t := h.terminals[peer.Name]
	l, e := rdplink.Accept(ctx, secure, h.cfg.AgentTerminals[t.name].Access.Handshake(t.caps, true))
	if e != nil {
		return
	}
	s := &agentSession{tag, l}
	t.mu.Lock()
	for _, old := range t.sessions {
		if old.tag == tag && old.link.State() != "offline" {
			t.mu.Unlock()
			l.Close()
			return
		}
	}
	t.sessions[l.ID()] = s
	t.mu.Unlock()
	defer func() { t.mu.Lock(); delete(t.sessions, l.ID()); t.mu.Unlock() }()
	timer := time.NewTicker(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-l.Done():
			return
		case <-h.ctx.Done():
			l.Close()
			return
		case <-timer.C:
			if !t.authorized() {
				l.Close()
				return
			}
		}
	}
}
func (t *agentTerminal) current(id, method string) *agentSession {
	if !t.authorized() || !slices.Contains(t.caps, method) {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.sessions[id]
	if s == nil || s.link.State() != "online" || !s.link.Supports(method) {
		return nil
	}
	return s
}
func (t *agentTerminal) has(method string) bool {
	if method == "status" || method == "task_status" {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range t.sessions {
		if s.link.State() == "online" && s.link.Supports(method) {
			return true
		}
	}
	return false
}
func (t *agentTerminal) status() object {
	rows := []object{}
	t.mu.Lock()
	for id, s := range t.sessions {
		methods := []string{}
		for _, m := range t.caps {
			if s.link.Supports(m) && agentTools[m].name != "" {
				methods = append(methods, agentTools[m].name)
			}
		}
		slices.Sort(methods)
		rows = append(rows, object{"session": id, "access_mode": t.hub.cfg.AgentTerminals[t.name].Access.Negotiated(s.link), "state": s.link.State(), "last_seen_ms": s.link.Last().UnixMilli(), "tools": methods})
	}
	t.mu.Unlock()
	next, _ := uuid.NewV7()
	return object{"success": true, "terminal": t.name, "protocol": rdplink.Version, "sessions": rows, "next_request_id": next.String()}
}
