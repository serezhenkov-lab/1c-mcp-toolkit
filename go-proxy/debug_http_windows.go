package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 1C looks up response keys by their exact Go canonical spelling.
const httpDebugHeader = "X-Toolkit-Http-Debug"

// A polling form cannot service a debug command at a breakpoint. Only a
// configured local dbgs is used. The form confirms the port, never picks it.
type httpDebugger struct {
	localDebugger
	lane                *lane
	lease               *formLease
	lifetime            context.Context
	cancel              context.CancelFunc
	number              int
	config              httpDebugConfig
	targetID, sessionID uuid.UUID // pinned under localDebugger.mu
}

func (d *httpDebugger) validLocked() bool {
	l := d.lane
	f := l.registration.forms[d.lease.instance]
	return d.lifetime.Err() == nil && l.httpDebug == d && !l.fileChannel &&
		!l.retired && !l.parked && !l.blocked && !l.resetting && l.restricted == "" &&
		l.host == nil && !l.hostReleased && len(l.registration.forms) == 1 &&
		l.registration.database == d.config.DatabaseID && f.lease == d.lease &&
		f.attempt == d.lease.attempt && d.lease.current() && l.registration.route == d.lease.stamp()
}

func (d *httpDebugger) freshLocked() bool {
	return time.Since(d.lane.registration.forms[d.lease.instance].seen) < registrationTTL
}

// The stopped client cannot renew its lease. Only let its existing owner
// inspect the stop and finish work while the registration is stale.
func debugCleanupAllowed(name string) bool {
	switch name {
	case "debug_status", "debug_wait_for_stop", "debug_get_call_stack", "debug_get_variables",
		"debug_continue", "debug_clear_breakpoint", "debug_detach", "debug_measure_stop", "debug_measure_clear":
		return true
	}
	return false
}

func (l *lane) dropHTTPDebugLocked() {
	if d := l.httpDebug; d != nil {
		l.httpDebug = nil
		d.cancel() // The worker resumes/detaches outside the router and lane locks.
		l.publication = l.publication.filterHTTPDebug(false, false)
	}
}

func (p toolPublication) filterHTTPDebug(valid, fresh bool) toolPublication {
	if p.Mode != "http_debug" || valid && fresh {
		return p
	}
	out := toolPublication{Mode: "http", Names: []string{}}
	if valid {
		out.Mode = p.Mode
	}
	for _, name := range p.Names {
		if !strings.HasPrefix(name, "debug_") || valid && debugCleanupAllowed(name) {
			out.Names = append(out.Names, name)
		}
	}
	return out
}

// Called only from GET /1c/poll after registration commit. Do not accept
// monitor diagnostics, embedded server headers, or MCP headers as evidence.
func (r *channelRegistry) negotiateHTTPDebug(b channelBinding, instance, receipt string, h http.Header) bool {
	cfg, ok := r.cfg.DebugHTTPChannels[b.name]
	if !ok || cfg.DatabaseID != b.database || b.file || receipt == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return false
	}
	r.router.Lock()
	defer r.router.Unlock()
	l := r.lanes[b.name]
	if l == nil || l.fileChannel {
		return false
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	f := l.registration.forms[instance]
	if f.receipt != receipt || f.lease == nil || !f.lease.current() || len(l.registration.forms) != 1 ||
		l.host != nil || l.hostReleased || l.parked || l.retired || l.registration.database != cfg.DatabaseID {
		return false
	}
	var number int
	if values := h.Values(httpDebugHeader); len(values) == 1 {
		if text, found := strings.CutPrefix(values[0], receipt+"/"+strconv.Itoa(cfg.Port)+"/"); found {
			if n, err := strconv.ParseInt(text, 10, 32); err == nil && n > 0 && text == strconv.FormatInt(n, 10) {
				number = int(n)
			}
		}
	}
	if old := l.httpDebug; old != nil {
		if old.number == number && old.validLocked() {
			return true
		}
		l.dropHTTPDebugLocked()
		delete(r.servers, b.name)
		l.publishLocked(false)
	}
	if number == 0 {
		return true
	}
	d := &httpDebugger{lane: l, lease: f.lease, number: number, config: cfg}
	d.lifetime, d.cancel = context.WithCancel(r.ctx)
	d.client = newDBGSClient(cfg.Port)
	d.client.checkClient = d.pinClient
	d.profiles = r.cfg.fileProfiles
	if cfg.ShareFileProfiles && r.cfg.debugFile || r.cfg.DebugDVCChannels[l.name].ShareLocalProfiles {
		d.transferRoute = func() (profileRoute, bool) {
			l.mutex.Lock()
			defer l.mutex.Unlock()
			return profileRoute{channel: l.name, lease: d.lease, config: d.config, number: d.number, client: d.targetID, session: d.sessionID},
				d.validLocked() && d.freshLocked() && d.targetID != uuid.Nil && d.sessionID != uuid.Nil
		}
	}
	l.httpDebug = d
	delete(r.servers, b.name)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		<-d.lifetime.Done()
		d.close()
	}()
	return true
}

func (d *httpDebugger) pinClient(t dbgsTarget) error {
	id, e1 := uuid.Parse(t.ID)
	session, e2 := uuid.Parse(t.SessionID)
	if e1 != nil || e2 != nil || id == uuid.Nil || session == uuid.Nil ||
		!strings.EqualFold(t.BaseID, d.config.InfobaseID) || t.Number != d.number ||
		d.targetID != uuid.Nil && (d.targetID != id || d.sessionID != session) {
		return errors.New("dbgs target does not match this form registration")
	}
	d.lane.mutex.Lock()
	defer d.lane.mutex.Unlock()
	if !d.validLocked() || !d.freshLocked() {
		return errors.New("stale form registration")
	}
	d.targetID, d.sessionID = id, session
	return nil
}

// Keep the journal key byte-for-byte compatible with existing HTTP history.
// Only an independently verified file target with a private key can reuse it.
func (cfg httpDebugConfig) profileScope(channel string, target, session uuid.UUID, owner string, key [32]byte) string {
	identity := "session:" + owner
	if key != [32]byte{} {
		identity = "key:" + string(key[:])
	}
	return fmt.Sprintf("http:%x", sha256.Sum256([]byte(channel+":"+cfg.DatabaseID+":"+cfg.InfobaseID+":"+target.String()+":"+session.String()+":"+identity)))
}

func (d *httpDebugger) call(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	stop := context.AfterFunc(d.lifetime, cancel)
	defer stop()
	owner, extra, err := debugCaller(ctx, cancel, d.lane.name, req)
	if err != nil {
		return fileDebugResult(nil, err)
	}
	d.lane.mutex.Lock()
	valid := d.validLocked()
	fresh := d.freshLocked()
	d.lane.mutex.Unlock()
	name := req.Params.Name
	// A stopped target cannot poll. Do not take away its existing owner's
	// stack, resume and cleanup path just because the heartbeat is old.
	if valid && !fresh && name == "debug_status" && (d.session == nil || d.owner != owner) {
		return fileDebugResult(object{"available": false, "reason": "stale form registration"}, nil)
	}
	if !valid || !fresh && (d.session == nil || d.owner != owner || !debugCleanupAllowed(name)) {
		return fileDebugResult(nil, errors.New("stale form registration"))
	}
	if name == "debug_attach" && d.profiles.hasTransfer(d.lane.name) {
		return fileDebugResult(nil, errors.New("recover the active measurement first"))
	}
	scope := ""
	if strings.HasPrefix(name, "debug_measure_") {
		if d.session == nil && d.transferRoute != nil && d.profiles.hasTransfer(d.lane.name) {
			route := profileRoute{channel: d.lane.name, lease: d.lease, config: d.config, number: d.number}
			target, ok := d.profiles.pendingClient(ctx, route, profileKey(extra))
			if !ok || d.pinClient(target) != nil {
				return fileDebugResult(nil, errProfileRecovery)
			}
		} else if d.session == nil {
			// History also requires proof of the target in this registration.
			status := d.embeddedStatus(ctx, owner, d.number, debugTargetOptions{})
			if status["available"] != true {
				return fileDebugResult(nil, errors.New("debug target unavailable"))
			}
		}
		scope = d.config.profileScope(d.lane.name, d.targetID, d.sessionID, owner, profileKey(extra))
	}
	existing, previousOwner := d.session, d.owner
	var value any
	if name == "debug_status" && d.session == nil && d.transferRoute != nil && d.profiles.hasTransfer(d.lane.name) {
		route := profileRoute{channel: d.lane.name, lease: d.lease, config: d.config, number: d.number}
		value = d.profiles.pendingStatus(ctx, route, profileKey(extra), req.Params.Arguments, d.pinClient)
	} else {
		value, err = d.callBound(ctx, owner, d.number, scope, name, req.Params.Arguments, extra)
	}
	d.watchDebugOwner(req.Session, owner, existing, previousOwner, nil)
	if status, ok := value.(object); ok && name == "debug_status" && d.profiles == nil {
		status["profiles_available"] = false
		status["profiles_reason"] = "profile journal unavailable"
	}
	if d.lifetime.Err() != nil {
		return fileDebugResult(nil, errors.New("consumer_changed"))
	}
	return fileDebugResult(value, err)
}
