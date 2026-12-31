//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"

	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sync"

	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func writeJSON(w http.ResponseWriter, status int, body object) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func run() error {
	if len(os.Args) > 1 && os.Args[1] == "-rdp-project" {
		return localProject(os.Args[2:], os.Stdout)
	}
	cfg, err := readSettings()
	if err != nil {
		return err
	}
	if cfg.setMonitorPassword {
		return setMonitorPassword(cfg.configPath)
	}
	if err := cfg.reserveDormantDVC(); err != nil {
		return err
	}
	index, err := loadCatalog()
	if err != nil {
		return err
	}
	listen, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Port)))
	if err != nil {
		return err
	}
	defer listen.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	fail := make(chan error, 1)
	var mu sync.Mutex
	lanes := map[string]*lane{}
	servers := map[string]*mcp.Server{}
	mux := http.NewServeMux()
	var monitor *proxyMonitor
	if cfg.Monitor.Enabled {
		monitor, err = startMonitor(cfg, func(name string) *lane {
			mu.Lock()
			defer mu.Unlock()
			return lanes[name]
		})
		if err != nil {
			log.Print("Monitor unavailable: check local owner access and monitor settings")
		} else {
			defer monitor.close()
			mux.Handle("/ui", monitor)
			mux.Handle("/ui/", monitor)
		}
	}
	for _, name := range cfg.Channels {
		dir := filepath.Join(cfg.exchange, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		lock, err := lockDir(dir)
		if err != nil {
			return err
		}
		defer lock.Close()
		l := newLane(name)
		l.monitor = monitor
		l.ctx = ctx
		l.blocked = true
		l.fileChannel = true
		l.diag.reason = "initializing"
		l.localRecovery = cfg.localRecovery
		lanes[name] = l
	}
	j, err := openJournal(cfg.journal)
	if err != nil {
		return err
	}
	defer j.close()
	if monitor != nil {
		monitor.mainJournal = j
	}
	removal, err := openRemoval(cfg, j, monitor, &mu, lanes, servers)
	if err != nil {
		return err
	}
	cfg.removedChannels = removal.removed
	if monitor != nil {
		monitor.actions = map[string]channelAction{"reset": resetAction(), "reconcile": {dvcReviewLocked: (*dvcRoute).reviewLocked}}
	}
	j.interval = time.Duration(cfg.JournalCleanupInterval)
	var workers sync.WaitGroup
	var profiles *profileStore
	defer func() {
		cancel()
		workers.Wait()
		if profiles != nil {
			profiles.db.Close()
		}
	}()
	workers.Add(1)
	go func() { defer workers.Done(); j.maintain(ctx) }()
	if cfg.debugFile || cfg.debugPort != 0 || len(cfg.DebugHTTPChannels) != 0 || len(cfg.DebugDVCChannels) != 0 {
		profiles, err = openProfiles(filepath.Dir(cfg.journal), time.Now)
		if err != nil {
			log.Printf("profile journal unavailable: %v", err)
		} else {
			workers.Add(1)
			go func() { defer workers.Done(); profiles.maintain(ctx) }()
		}
	}
	cfg.fileProfiles = profiles
	for _, l := range lanes {
		l.debugger = cfg.newFileDebugger(l, cfg.Channels)
		if l.debugger != nil {
			defer l.debugger.close()
		}
		fileCtx, stopFiles := context.WithCancel(ctx)
		l.stopFiles = stopFiles
		workers.Add(2)
		go func() { defer workers.Done(); l.serveFiles(fileCtx, cfg.exchange, j) }()
		go func() { defer workers.Done(); l.observeForms(fileCtx) }()
	}
	if cfg.localReview {
		h, owner, err := reviewPipe()
		if err != nil {
			return err
		}
		files := maps.Clone(lanes)
		workers.Add(1)
		go func() { defer workers.Done(); serveReviews(ctx, h, owner, files) }()
	}
	if name := cfg.httpChannel; name != "" {
		l := newLane(name)
		l.ctx, l.monitor, l.configuredHTTP = ctx, monitor, true
		lanes[name] = l
	}
	overview := &channelDirectory{router: &mu, lanes: lanes, scope: cfg.DiscoveryChannels}
	var registry *channelRegistry
	if cfg.AutoRegister {
		registry, err = openRegistry(ctx, cfg, j, monitor, &mu, lanes, servers)
		if err != nil {
			return err
		}
		defer registry.close()
		mux.HandleFunc("POST /1c/disconnect", registry.disconnect)
		mux.HandleFunc("GET /1c/transport", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Toolkit-Transport", "http")
			w.WriteHeader(http.StatusNoContent)
		})
	}
	var dvc *dvcHub
	removal.registry = registry
	if monitor != nil {
		if registry != nil {
			monitor.homes = &registry.homes
		}
		monitor.removal = removal
		monitor.actions["delete"] = channelAction{startLocked: removal.startLocked}
	}
	if cfg.RDP {
		dvc, err = openDVC(cfg, &mu, lanes, registry, index)
		if err != nil {
			return err
		}
		defer dvc.j.close()
		dvc.connectMonitor(monitor)
		// A prepared PC must receive the first invitation before it has any terminals.
		agents, e := openAgents(ctx, cfg, dvc)
		if e != nil {
			log.Print("RDP agent disabled: check local identity, trust, journal and policy")
		} else {
			defer agents.close()
			monitor.connectAgents(agents)
			dvc.agentStream = agents.accept
			mux.Handle("/mcp/rdp", agents)
		}
		listener, e := newDVCListener()
		if e != nil {
			return e
		}
		h, e := listener.create(true)
		if e != nil {
			return fmt.Errorf("DVC listener: %w", e)
		}
		runCtx, stop := context.WithCancel(ctx)
		var group sync.WaitGroup
		defer func() { stop(); group.Wait() }()
		group.Add(2)
		go func() { defer group.Done(); dvc.j.maintain(runCtx) }()
		go func() {
			defer group.Done()
			if e := listener.serve(runCtx, h, dvc.serve); e != nil {
				select {
				case fail <- e:
				case <-runCtx.Done():
				}
			}
		}()
	}
	laneFor := func(r *http.Request) *lane {
		name := channel(r)
		mu.Lock()
		defer mu.Unlock()
		l := lanes[name]
		if l == nil {
			l = newLane(name)
			l.monitor = monitor
			l.ctx = ctx
			lanes[name] = l
		}
		return l
	}
	serverForLane := func(l *lane) *mcp.Server {
		mu.Lock()
		defer mu.Unlock()
		if current := lanes[l.name]; current != nil {
			l = current
		} else {
			return toolServer(l, j, index, overview)
		}
		s := servers[l.name]
		if s == nil {
			s = toolServerWithDebugger(l, j, index, overview, l.debugger)
			servers[l.name] = s
		}
		return s
	}
	if monitor != nil && monitor.history.db != nil {
		// Register configured routes even if no client ever asks for tools/list.
		// Never create a lane from a monitor label or a dormant binding.
		for name, c := range monitor.visible() {
			if c.dvc == nil && !c.obsolete && (name == cfg.httpChannel || slices.Contains(cfg.Channels, name)) {
				if l := monitor.lookup(name); l != nil {
					serverForLane(l)
				}
			}
		}
		workers.Add(1)
		go func() { defer workers.Done(); monitor.sampleCatalogs(ctx) }()
	}
	mcpHandler := channelMCPHandler(func(r *http.Request) *mcp.Server { return serverForLane(laneFor(r)) })
	if cfg.debugPort != 0 {
		debugger := newLocalDebugger(cfg.debugPort)
		debugger.registry, debugger.monitor = registry, monitor
		debugger.profiles = profiles
		defer debugger.close()
		mux.Handle("/debug/mcp", debugger.handler(ctx))
		mux.HandleFunc("/internal/embedded-debug", debugger.embeddedHTTP(ctx))
	}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		state := object{"journal": j.report(), "status": "healthy", "implementation": "toolkit-proxy-go", "mcp_endpoint": "/mcp"}
		if cfg.RDPEnvironment != "" {
			state["rdp_environment"] = cfg.RDPEnvironment
		}
		pending, active, sessions := 0, 0, 0
		sessionCounts := map[string]int{}
		details := []object{}
		perChannel := map[string]int{}
		mu.Lock()
		snapshot, services := maps.Clone(lanes), maps.Clone(servers)
		mu.Unlock()
		includeNames := strings.EqualFold(os.Getenv("HEALTH_INCLUDE_CHANNEL_DETAILS"), "true")
		for name, l := range snapshot {
			l.mutex.Lock()
			visible := l.registration.available(time.Now())
			l.mutex.Unlock()
			if visible && l.available.Load() {
				active++
			}
			status := l.status()
			count := status["awaiting_result_count"].(int) + status["queued_count"].(int)
			if count > 0 {
				pending += count
				perChannel[name] = count
			}
			if l.fileChannel && (visible || count > 0) {
				admission := status["admission"].(string)
				label := admission
				if admission == "open" {
					label = "ready"
				}
				if admission == "blocked" || admission == "checking" {
					state["file_channel"] = "blocked"
				} else if admission == "read_only" && state["file_channel"] == nil {
					state["file_channel"] = "read_only"
				}
				item := object{"state": label, "admission": admission, "readiness": status["readiness"], "reason": status["recovery"].(object)["reason"], "queued_count": status["queued_count"], "awaiting_result_count": status["awaiting_result_count"]}
				if includeNames {
					item["channel"] = name
				}
				details = append(details, item)
			}
		}
		for name, s := range services {
			for range s.Sessions() {
				sessions++
				sessionCounts[name]++
			}
		}
		state["active_sessions_count"] = sessions
		state["file_channels"] = len(details)
		if len(details) > 0 && state["file_channel"] == nil {
			state["file_channel"] = "ready"
		}
		state["pending_commands"] = pending
		state["pending_channels_count"] = len(perChannel)
		state["active_channels_count"] = active
		state["file_recovery"] = details
		if includeNames {
			state["pending_commands_by_channel"] = perChannel
			state["active_sessions_by_channel"] = sessionCounts
		}
		writeJSON(w, 200, state)
	})
	mux.Handle("/mcp", mcpHandler)
	mux.Handle("/mcp/message", mcpHandler)
	mountHost(mux, laneFor, registry)
	mountHTTPForms(mux, laneFor, registry, j)
	mux.HandleFunc("GET /1c/commands/status", func(w http.ResponseWriter, r *http.Request) {
		l := laneFor(r)
		body, e := commandStates(l, r)
		if e != nil {
			writeJSON(w, 400, failure(e.Error()))
			return
		}
		writeJSON(w, 200, body)
	})
	mux.HandleFunc("GET /1c/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, laneFor(r).channelStatus())
	})
	mux.HandleFunc("/api/{tool}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("tool")
		d := index[name]
		if d == nil || name == "get_operation" || name == "execute_code_operation" {
			http.NotFound(w, r)
			return
		}
		a := object{}
		if r.Method == "GET" && name == "get_metadata" {
			for k, vs := range r.URL.Query() {
				if k == "channel" {
					continue
				}
				v := vs[0]
				switch k {
				case "sections", "meta_type":
					var values []any
					for _, value := range vs {
						for _, part := range strings.Split(value, ",") {
							if clean := strings.TrimSpace(part); clean != "" {
								values = append(values, clean)
							}
						}
					}
					if len(values) > 0 {
						a[k] = values
					}
				case "limit", "offset", "types_offset", "types_limit":
					n, err := strconv.Atoi(v)
					if err != nil {
						http.Error(w, "invalid integer", 400)
						return
					}
					a[k] = float64(n)
				default:
					a[k] = v
				}
			}
		} else if r.Method == "POST" {
			if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
				writeJSON(w, 415, failure("Content-Type must be application/json"))
				return
			}
			if r.ContentLength != 0 {
				dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20))
				dec.UseNumber()
				if dec.Decode(&a) != nil || dec.Decode(new(any)) != io.EOF {
					http.Error(w, "invalid JSON", 400)
					return
				}
			}
		} else {
			w.WriteHeader(405)
			return
		}
		out, e := d.execute(r.Context(), laneFor(r), j, a)
		if e != nil {
			writeJSON(w, 500, failure(e.Error()))
			return
		}
		if msg, _ := out["error"].(string); strings.HasPrefix(msg, "invalid_params") {
			writeJSON(w, 422, out)
			return
		}
		writeJSON(w, 200, out)
	})
	connector := channelConnector{registry: registry, dormant: cfg.dormantDVC, protected: dvc, removal: removal, local: mux}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, e := net.SplitHostPort(r.Host)
		if e != nil || host != "127.0.0.1" && !strings.EqualFold(host, "localhost") {
			http.Error(w, "invalid host", 403)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
			http.Error(w, "invalid origin", 403)
			return
		}
		connector.ServeHTTP(w, r)
	}), ReadHeaderTimeout: 5 * time.Second}
	defer server.Close()
	go func() { fail <- server.Serve(listen) }()
	log.Printf("MCP listening on %s", listen.Addr())
	select {
	case <-ctx.Done():
		return nil
	case err = <-fail:
		return err
	}
}
func mountHTTPForms(mux *http.ServeMux, laneFor func(*http.Request) *lane, registry *channelRegistry, j *journal) {
	mux.HandleFunc("GET /1c/poll", func(w http.ResponseWriter, r *http.Request) {
		l := laneFor(r)
		l.mutex.Lock()
		epoch := l.epoch
		l.mutex.Unlock()
		if l.fileChannel && (registry == nil || r.Header.Get("X-Toolkit-Instance") == "") {
			writeJSON(w, 409, failure("channel_conflict"))
			return
		}
		timeout := 0.0
		if val := r.URL.Query().Get("timeout"); val != "" {
			s, e := strconv.ParseFloat(val, 64)
			if e != nil || math.IsNaN(s) || math.IsInf(s, 0) || s < 0 {
				http.Error(w, "invalid timeout", 400)
				return
			}
			timeout = min(s, 30)
		}
		w.Header().Set("X-Toolkit-Details", "1")
		if registry != nil && r.Header.Get("X-Toolkit-Instance") != "" {
			if !registry.poll(w, r, l) {
				return
			}
			if l.fileChannel {
				l = laneFor(r)
				if l.fileChannel {
					writeJSON(w, 409, failure("channel_conflict"))
					return
				}
				l.mutex.Lock()
				epoch = l.epoch
				l.mutex.Unlock()
			}
		} else if !registry.claimLegacy(l, func() bool {
			return l.legacyPoll(r.Header.Get("X-Toolkit-Instance"), r.Header.Get("X-Toolkit-Attempt"))
		}) {
			writeJSON(w, 409, failure("channel busy"))
			return
		}
		if l.connectionHeader(r.Header.Get("X-Toolkit-Connection"), r.Header.Get("X-Toolkit-Instance"), r.Header.Get("X-Toolkit-Attempt")) {
			w.Header().Set("X-Toolkit-Cached", "1")
		}
		ctx, done := context.WithTimeout(r.Context(), time.Duration(timeout*float64(time.Second)))
		defer done()
		versions := r.Header.Values("X-Toolkit-Result-Receipt")
		replay := len(versions) == 1 && versions[0] == "1"
		if body, ok := l.pollHTTP(ctx, "", epoch, r.Header.Get("X-Toolkit-Instance"), w.Header().Get("X-Toolkit-Lease"), r.Header.Get("X-Toolkit-Result-Lease") == "1", replay); ok {
			if r.URL.Query().Get("request_state_version") == "1" {
				body["request_state_version"] = 1
				body["remaining_ms"] = l.remaining(body["id"].(string))
			}
			writeJSON(w, 200, body)
		} else {
			w.WriteHeader(204)
		}
	})
	mux.HandleFunc("POST /1c/result", func(w http.ResponseWriter, r *http.Request) {
		l := laneFor(r)
		if l.fileChannel {
			http.Error(w, "file channel", 409)
			return
		}
		var body object
		var input io.Reader = http.MaxBytesReader(w, r.Body, 32<<20)
		lease := r.Header.Get("X-Toolkit-Lease")
		if len(r.Header.Values("X-Toolkit-Lease")) > 1 {
			http.Error(w, "unknown or invalid result", 409)
			return
		}
		// Digest the exact bytes, including whitespace, before the journal can
		// replace an oversized body with its summary. Do not copy the body.
		hash := sha256.New()
		if lease != "" {
			input = io.TeeReader(input, hash)
		}
		dec := json.NewDecoder(input)
		dec.UseNumber()
		if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "invalid JSON", 400)
			return
		}
		if !l.finishHTTPResult(body, r.Header.Get("X-MCP-Host-Lease"), lease, hash.Sum(nil), j) {
			http.Error(w, "unknown or invalid result", 409)
			return
		}
		writeJSON(w, 200, object{"success": true, "status": "ok"})
	})
}

func isSSERequest(r *http.Request) bool {
	return r.URL.Query().Has("sessionid") || (r.Method == "GET" && strings.Contains(r.Header.Get("Accept"), "text/event-stream") && r.Header.Get("Mcp-Session-Id") == "" && r.Header.Get("Mcp-Protocol-Version") == "")
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
