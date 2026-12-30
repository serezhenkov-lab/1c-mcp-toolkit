package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const dvcDebugCap = "debug_relay_v1"
const dvcDebugAliasCap = "debug_alias_v1"

// The administrator always pins the form, Toolkit database and local port.
// Only an explicit opt-in delegates the transient dbgs identity to the agent.
type dvcDebugConfig struct {
	Binding            string `json:"binding_id"`
	DatabaseID         string `json:"database_id"`
	InfobaseID         string `json:"infobase_id,omitempty"`
	AutoInfobaseID     bool   `json:"auto_infobase_id,omitempty"`
	Port               int    `json:"port"`
	ShareLocalProfiles bool   `json:"share_local_profiles,omitempty"`
}

func (cfg settings) validateDebugDVCChannels() error {
	if len(cfg.DebugDVCChannels) == 0 {
		return nil
	}
	if !cfg.RDP || len(cfg.DebugDVCChannels) > maxBindings {
		return errors.New("debug_dvc_channels requires rdp_dvc and at most 128 names")
	}
	names, bindings := map[string]bool{}, map[string]bool{}
	for name, c := range cfg.DebugDVCChannels {
		key := strings.ToLower(name)
		if !validChannel.MatchString(name) || !filepath.IsLocal(name) || names[key] || bindings[c.Binding] ||
			!dvcUUID(c.Binding) || !databaseID.MatchString(c.DatabaseID) || c.Port < 1 || c.Port > 65535 {
			return errors.New("invalid or conflicting debug_dvc_channels entry")
		}
		if c.AutoInfobaseID {
			if c.InfobaseID != "" || c.ShareLocalProfiles || c.Port < 1024 {
				return errors.New("auto_infobase_id requires a dedicated agent port without infobase_id or share_local_profiles")
			}
		} else if !dvcUUID(c.InfobaseID) {
			return errors.New("debug_dvc_channels requires infobase_id or explicit auto_infobase_id")
		}
		if c.ShareLocalProfiles {
			local, ok := cfg.DebugHTTPChannels[name]
			if !ok || local.DatabaseID != c.DatabaseID || local.InfobaseID != c.InfobaseID || local.Port != c.Port {
				return errors.New("share_local_profiles requires the same database and service in debug_http_channels")
			}
		}
		names[key], bindings[c.Binding] = true, true
	}
	return nil
}

type debugExchange struct {
	ctx    context.Context
	id     string
	data   []byte
	result chan debugReply
}
type debugReply struct {
	Generation string `json:"generation"`
	ID         string `json:"id"`
	Status     int    `json:"status"`
	Body       string `json:"body"`
	Error      string `json:"error"`
}
type dvcDebugger struct {
	localDebugger
	config              dvcDebugConfig
	link                *dvcSession
	number              int
	targetID, sessionID uuid.UUID
	aliasSupported      bool
	proof               *agentDebugProof // guarded by the debugger mutex
	requests            chan debugExchange
	pending             map[string]debugExchange // accessed only on the DVC loop
}

func (s *dvcSession) debugger(cfg dvcDebugConfig, raw json.RawMessage) *dvcDebugger {
	var announced struct {
		Port     int    `json:"port"`
		Number   int    `json:"number"`
		Instance string `json:"instance"`
	}
	if !dvcFields(raw, "port number", "instance") || dvcDecode(raw, &announced) != nil ||
		announced.Instance != "" && announced.Instance != s.lease.instance ||
		announced.Port != cfg.Port || announced.Number <= 0 || announced.Number > 2147483647 {
		return nil
	}
	d := &dvcDebugger{link: s, config: cfg, number: announced.Number, requests: make(chan debugExchange), pending: make(map[string]debugExchange)}
	d.client = dbgsClient{endpoint: "http://127.0.0.1/e1crdbg/rdbg", checkClient: d.pinClient,
		http: &http.Client{Transport: d, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	d.profiles = s.route.h.profiles
	if cfg.ShareLocalProfiles && announced.Instance != "" && s.route.h.registry != nil {
		local := s.route.h.registry.cfg.DebugHTTPChannels[s.route.name]
		if local.Port == cfg.Port && local.InfobaseID == cfg.InfobaseID && local.DatabaseID == cfg.DatabaseID {
			d.transferRoute = func() (profileRoute, bool) {
				return profileRoute{channel: s.route.name, lease: s.lease, config: local, number: d.number, client: d.targetID, session: d.sessionID},
					d.targetID != uuid.Nil && d.sessionID != uuid.Nil && d.active()
			}
		}
	}
	return d
}

func (d *dvcDebugger) pinClient(t dbgsTarget) error {
	target, err1 := uuid.Parse(t.ID)
	session, err2 := uuid.Parse(t.SessionID)
	if d.config.AutoInfobaseID && (d.proof == nil || t.Type != d.proof.kind || !strings.EqualFold(t.Alias, d.client.alias)) ||
		err1 != nil || err2 != nil || target == uuid.Nil || session == uuid.Nil || t.Number != d.number ||
		!strings.EqualFold(t.BaseID, d.config.InfobaseID) || d.targetID != uuid.Nil && (target != d.targetID || session != d.sessionID) {
		return errors.New("dbgs target does not match this DVC registration")
	}
	d.targetID, d.sessionID = target, session
	return nil
}

func (d *dvcDebugger) active() bool {
	r := d.link.route
	r.mu.Lock()
	valid := r.active == d.link && !r.resetting && d.link.formServer != nil && d.link.lease.current() && r.stage != "stopping"
	r.mu.Unlock()
	return valid && r.credentialValid()
}

// Only the DVC loop writes packets. The relay has its own request IDs and
// does not take form credit, so a stopped BSL handler cannot block Continue.
func (d *dvcDebugger) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	body, err := io.ReadAll(io.LimitReader(req.Body, (64<<10)+1))
	if err != nil || len(body) > 64<<10 {
		return nil, errors.New("invalid dbgs request body")
	}
	ctx := req.Context()
	id := uuid.NewString()
	query := req.URL.Query()
	frame := object{"generation": d.link.gen, "id": id, "cmd": query.Get("cmd"), "dbgui": query.Get("dbgui"), "body": string(body)}
	// Only the debugger holding the shared profile reservation may keep
	// its UI across a disconnect. Stop always releases that reservation.
	if query.Get("cmd") == "setMeasureMode" && d.transfer != nil &&
		!strings.Contains(string(body), "<measureModeSeanceID>"+uuid.Nil.String()+"</measureModeSeanceID>") {
		frame["retain"] = true
	}
	data, err := json.Marshal(frame)
	if err != nil || len(data) > d.link.w.lim.limit(dDebugRequest) {
		return nil, errors.New("debug request too large")
	}
	x := debugExchange{ctx: ctx, id: id, data: data, result: make(chan debugReply, 1)}
	select {
	case <-d.link.stopped:
		return nil, errors.New("consumer_changed")
	case <-ctx.Done():
		return nil, ctx.Err()
	case d.requests <- x:
	}
	select {
	case <-d.link.stopped:
		return nil, errors.New("consumer_changed")
	case <-ctx.Done():
		return nil, ctx.Err()
	case out := <-x.result:
		if out.Error != "" {
			return nil, errors.New(out.Error)
		}
		return &http.Response{StatusCode: out.Status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(out.Body)), Request: req}, nil
	}
}

func (d *dvcDebugger) forward(x debugExchange) bool {
	if x.ctx.Err() != nil {
		return true
	}
	if !d.active() {
		x.result <- debugReply{Error: "consumer_changed"}
		return true
	}
	if len(d.pending) >= 3 {
		x.result <- debugReply{Error: "debug service busy"}
		return true
	}
	d.pending[x.id] = x
	return d.link.w.write(dDebugRequest, x.data) == nil
}

func (d *dvcDebugger) receive(raw []byte) bool {
	var out debugReply
	if dvcDecode(raw, &out) != nil || out.Generation != d.link.gen {
		return false
	}
	x, ok := d.pending[out.ID]
	if !ok {
		return false
	}
	if out.Error != "" {
		if !dvcFields(raw, "generation id error") {
			return false
		}
		if out.Error != "debug_response_too_large" {
			out.Error = "debug_service_unavailable"
		}
	} else if !dvcFields(raw, "generation id status body") || out.Status < 100 || out.Status > 599 {
		return false
	}
	delete(d.pending, out.ID)
	x.result <- out
	return true
}

func (r *dvcRoute) debugHandler(gen string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		r.mu.Lock()
		var d *dvcDebugger
		if s := r.active; s != nil && s.gen == gen && s.formServer != nil {
			d = s.debug
		}
		r.mu.Unlock()
		if d == nil {
			return fileDebugResult(nil, errors.New("consumer_changed"))
		}
		return d.call(ctx, req)
	}
}

func (d *dvcDebugger) call(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	owner, extra, err := debugCaller(ctx, cancel, d.link.route.name, req)
	if err != nil {
		return fileDebugResult(nil, err)
	}
	if !d.active() {
		return fileDebugResult(nil, errors.New("consumer_changed"))
	}
	name := req.Params.Name
	if d.config.AutoInfobaseID && !d.proof.valid(d.link.gen) {
		// Loss of the agent must not strand an already stopped client.
		if name == "debug_status" {
			return fileDebugResult(object{"available": false, "session_number": d.number,
				"reason": "agent debug binding unverified", "profiles_available": false}, nil)
		}
		if d.session == nil || owner != d.owner || (name != "debug_continue" && name != "debug_detach" &&
			name != "debug_clear_breakpoint" && name != "debug_measure_stop") {
			return fileDebugResult(nil, errors.New("agent debug binding unverified"))
		}
	}
	channel := d.link.route.name
	key := profileKey(extra)
	pending := d.profiles.hasTransfer(channel)
	if pending && name == "debug_attach" {
		return fileDebugResult(nil, errors.New("recover the active measurement first"))
	}
	if pending && d.transferRoute != nil && d.session == nil && name == "debug_status" {
		route, _ := d.transferRoute()
		return fileDebugResult(d.profiles.pendingStatus(ctx, route, key, req.Params.Arguments, d.pinClient), nil)
	}
	scope := ""
	if strings.HasPrefix(name, "debug_measure_") {
		if d.transferRoute != nil && key != [32]byte{} {
			scope, err = d.sharedScope(ctx, owner, name, key)
			if err != nil {
				return fileDebugResult(nil, err)
			}
		} else {
			if d.session == nil && d.embeddedStatus(ctx, owner, d.number, debugTargetOptions{})["available"] != true {
				return fileDebugResult(nil, errors.New("debug target unavailable"))
			}
			cfg := httpDebugConfig{DatabaseID: d.config.DatabaseID, InfobaseID: d.config.InfobaseID}
			scope = cfg.profileScope("dvc:"+d.config.Binding+":"+d.link.route.name, d.targetID, d.sessionID, owner, profileKey(extra))
		}
	}
	existing, previousOwner := d.session, d.owner
	val, err := d.callBound(ctx, owner, d.number, scope, name, req.Params.Arguments, extra)
	d.watchDebugOwner(req.Session, owner, existing, previousOwner, nil)
	if status, ok := val.(object); ok && name == "debug_status" {
		if d.profiles == nil {
			status["profiles_available"] = false
			status["profiles_reason"] = "profile journal unavailable"
		} else if d.transferRoute != nil && key != [32]byte{} && status["available"] == true {
			// The terminal already confirmed its client. Only probe the PC
			// here, without exposing the other service's error or identity.
			if route, valid := d.transferRoute(); !valid || !d.localClientMatches(ctx, owner, route) {
				status["profiles_available"] = false
				status["profiles_reason"] = "shared profile target unavailable or changed"
			}
		}
	}
	if !d.active() {
		return fileDebugResult(nil, errors.New("consumer_changed"))
	}
	return fileDebugResult(val, err)
}

func (d *dvcDebugger) localClientMatches(ctx context.Context, owner string, route profileRoute) bool {
	local := localDebugger{client: newDBGSClient(route.config.Port)}
	defer local.client.http.CloseIdleConnections()
	if d.session == nil {
		t, ok := local.embeddedStatus(ctx, owner, d.number, debugTargetOptions{})["target"].(dbgsTarget)
		return ok && d.pinClient(t) == nil
	}
	probe := dbgsSession{client: local.client, debugger: d.session.debugger}
	t, err := probe.findTarget(ctx, d.number, debugTargetOptions{})
	return err == nil && d.pinClient(t) == nil
}

// Keep DVC private unless the administrator has pinned the SAME service on
// the PC and the authenticated form. Never send a parked UI ID over DVC.
func (d *dvcDebugger) sharedScope(ctx context.Context, owner, name string, key [32]byte) (string, error) {
	route, _ := d.transferRoute()
	cleanup := d.session != nil && d.owner == owner && d.session.measure != nil &&
		(name == "debug_measure_stop" || name == "debug_measure_clear")
	if d.session == nil && d.profiles.hasTransfer(route.channel) {
		t, ok := d.profiles.pendingClient(ctx, route, key)
		if !ok || d.pinClient(t) != nil {
			return "", errProfileRecovery
		}
	} else if !cleanup {
		if d.session == nil && d.embeddedStatus(ctx, owner, d.number, debugTargetOptions{})["available"] != true {
			return "", errProfileRecovery
		}
		if !d.localClientMatches(ctx, owner, route) {
			return "", errProfileRecovery
		}
	}
	route, valid := d.transferRoute()
	if !valid {
		return "", errProfileRecovery
	}
	return route.config.profileScope(route.channel, route.client, route.session, owner, key), nil
}
