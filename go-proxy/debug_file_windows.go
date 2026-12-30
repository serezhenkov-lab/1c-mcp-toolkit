package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/windows"
)

// dbgsFileTransport keeps the debugger protocol in Go. Only HTTP exchanges
// with the terminal's configured dbgs cross the file channel.
type dbgsFileTransport struct {
	lane  *lane
	epoch uint64
	dir   string
	done  <-chan struct{}
}

func (t dbgsFileTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	data, err := io.ReadAll(io.LimitReader(req.Body, (64<<10)+1))
	if err != nil || len(data) > 64<<10 {
		return nil, errors.New("invalid dbgs request body")
	}
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prefix := filepath.Join(t.dir, uuid.NewString())
	request, response := prefix+".dbgs-request", prefix+".dbgs-response"
	defer os.Remove(request)
	defer os.Remove(response)
	if t.lane != nil {
		select {
		case <-t.done:
			return nil, errors.New("consumer_changed")
		default:
		}
		t.lane.owner.Lock()
		if err := ctx.Err(); err != nil {
			t.lane.owner.Unlock()
			return nil, err
		}
		t.lane.mutex.Lock()
		stale := t.epoch != t.lane.epoch || t.lane.retired || t.lane.parked || t.lane.blocked || t.lane.restricted != ""
		t.lane.mutex.Unlock()
		if stale {
			t.lane.owner.Unlock()
			return nil, errors.New("consumer_changed")
		}
	}
	err = publish(request, object{"cmd": req.URL.Query().Get("cmd"),
		"dbgui": req.URL.Query().Get("dbgui"), "body": string(data)})
	if t.lane != nil {
		t.lane.owner.Unlock()
	}
	if err != nil {
		return nil, err
	}
	tick := time.NewTicker(75 * time.Millisecond)
	defer tick.Stop()
	for {
		reply, err := readObject(response, int64(6*dbgsResponseLimit(req.URL.Query().Get("cmd"))+4096))
		if err == nil {
			if message, _ := reply["error"].(string); message != "" {
				return nil, errors.New(message)
			}
			status, _ := reply["status"].(json.Number)
			code, _ := status.Int64()
			body, ok := reply["body"].(string)
			if !ok || code < 100 || code > 599 {
				return nil, errors.New("invalid dbgs file reply")
			}
			return &http.Response{StatusCode: int(code), Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, err
		}
		select {
		case <-t.done:
			return nil, errors.New("consumer_changed")
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}

type fileDebugBinding struct {
	epoch    uint64
	route    routeStamp
	lease    *formLease
	lifetime context.Context
	cancel   context.CancelFunc
}

type fileDebugger struct {
	localDebugger
	lane          *lane
	alias         string
	endpoint      fileDebugEndpoint
	dir           string
	number        int
	binding       *fileDebugBinding // write under both d.mu and lane.mutex; read under either
	profileConfig httpDebugConfig
	profileTarget fileProfileTarget
}

// Construct once, before publishing this lane. Dynamic names use a separate
// allowlist so an alias, a dbgs address or a previously deleted static channel
// cannot grant access to the debugger.
func (cfg settings) newFileDebugger(l *lane, allowed []string) *fileDebugger {
	if !cfg.debugFile || !l.fileChannel || !slices.Contains(allowed, l.name) {
		return nil
	}
	d := &fileDebugger{lane: l, alias: cfg.DebugFileAliases[l.name], endpoint: cfg.fileDebugEndpoints[l.name]}
	d.profileConfig = cfg.DebugHTTPChannels[l.name]
	d.profiles, d.onTimeout = cfg.fileProfiles, d.removeBinding
	if d.profileConfig.ShareFileProfiles {
		d.transferRoute = func() (profileRoute, bool) {
			p := d.profileTarget
			return profileRoute{channel: l.name, lease: p.lease, config: d.profileConfig, number: p.number, client: p.target, session: p.session},
				p.target != uuid.Nil && d.validProfileTarget(p, false)
		}
	}
	return d
}

// Called under lane.mutex. A dbgs exchange may hold d.mu while waiting for
// the lane, so revoke immediately and clean up without holding lane locks.
func (l *lane) endFileDebugLocked() {
	d := l.debugger
	if d == nil || d.binding == nil || d.binding.lifetime.Err() != nil {
		return
	}
	b := d.binding
	b.cancel()
	go d.cleanupBinding(b)
}

func (d *fileDebugger) cleanupBinding(b *fileDebugBinding) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.binding == b {
		d.discardBinding()
	}
}

// Called under d.mu. A queued cleanup may run after the next MCP call.
func (d *fileDebugger) staleBinding() bool {
	b := d.binding
	if b == nil {
		return false
	}
	l := d.lane
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return b.lifetime.Err() != nil || b.epoch != l.epoch || b.route != l.registration.route || !b.route.current() || l.retired || l.parked
}

func (d *fileDebugger) discardBinding() {
	d.binding.cancel()
	if !d.parkMeasurement() {
		d.finishProfile("consumer_changed")
		d.release()
	}
	d.removeBinding()
}

const fileDebugPhaseTimeout = 20 * time.Second

func (d *fileDebugger) prepare(ctx context.Context, route routeStamp) error {
	l := d.lane
	l.mutex.Lock()
	dir, epoch := l.directory, l.epoch
	if dir == "" || l.blocked || l.retired || l.parked || l.resetting || l.restricted != "" || route != l.registration.route || !route.current() {
		l.mutex.Unlock()
		return errors.New("file channel is unavailable")
	}
	var lease *formLease
	if d.profileConfig.ShareFileProfiles {
		lease = d.profileLeaseLocked(false)
		if lease == nil {
			l.mutex.Unlock()
			return errors.New("shared profiles require one current registered file form")
		}
	}
	d.binding = &fileDebugBinding{epoch: epoch, route: route, lease: lease}
	d.binding.lifetime, d.binding.cancel = context.WithCancel(context.Background())
	l.mutex.Unlock()
	ctx, cancel := context.WithTimeout(ctx, fileDebugPhaseTimeout)
	defer cancel()
	stop := context.AfterFunc(d.binding.lifetime, cancel)
	defer stop()
	id := uuid.NewString()
	binding := filepath.Join(dir, "debug-"+id)
	if err := os.Mkdir(binding, 0700); err != nil {
		return err
	}
	d.dir = binding
	if err := publish(filepath.Join(binding, "active"), object{"version": 1}); err != nil {
		return err
	}
	args := object{}
	if d.endpoint.port != 0 {
		args = object{"dbgs_host": d.endpoint.host, "dbgs_port": d.endpoint.port}
	}
	reply, err := l.send(ctx, &job{epoch: epoch, id: id, tool: "_debug_file_bind",
		args: args, done: make(chan object, 1)})
	if err != nil {
		return err
	}
	if reply["success"] != true {
		return fmt.Errorf("bind file debugger: %v", reply["error"])
	}
	result, _ := reply["result"].(object)
	number, _ := result["session_number"].(json.Number)
	value, _ := number.Int64()
	if value < 1 || value > 2147483647 {
		return errors.New("file channel returned an invalid 1C session number")
	}
	autoAlias, _ := result["infobase_alias"].(string)
	cluster, _ := result["clustered"].(bool)
	if d.endpoint.port != 0 && result["profile_bound"] != true {
		return errors.New("this Toolkit EPF does not support a dbgs address in the RDP channel profile")
	}
	if d.endpoint.port != 0 && autoAlias == "" {
		return errors.New("this 1C session did not report an infobase alias")
	}
	alias := d.alias
	if alias == "" {
		alias = autoAlias
	}
	d.number = int(value)
	d.client = dbgsClient{endpoint: "http://127.0.0.1/e1crdbg/rdbg", alias: alias,
		clusterServer: d.endpoint.port != 0 && cluster, http: &http.Client{
			Transport: dbgsFileTransport{dir: d.dir, lane: l, epoch: epoch, done: d.binding.lifetime.Done()}, Timeout: 8 * time.Second,
		}}
	if d.profileConfig.ShareFileProfiles {
		d.client.checkClient = d.pinProfileTarget
	}
	return nil
}

func (d *fileDebugger) removeBinding() {
	if d.binding != nil {
		d.binding.cancel()
		d.lane.mutex.Lock()
		d.binding = nil
		d.lane.mutex.Unlock()
	}
	if d.dir == "" {
		d.number = 0
		return
	}
	// Removing the marker stops its remote file worker.
	_ = removeFile(filepath.Join(d.dir, "active"))
	_ = os.Remove(d.dir)
	d.dir, d.number = "", 0
}

func (d *fileDebugger) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.parkMeasurement() {
		d.finishProfile("shutdown")
		d.release()
	}
	d.removeBinding()
}

// The SSE owner and its optional recovery credential come from the initial
// GET. A continuation POST cannot supply either on behalf of another client.
func debugCaller(ctx context.Context, cancel context.CancelFunc, channel string, req *mcp.CallToolRequest) (string, *mcp.RequestExtra, error) {
	owner := req.Session.ID()
	extra := req.Extra
	invalidKey := false
	if owner == "" {
		stream, ok := ctx.Value(sseBindingKey{}).(*sseBinding)
		if !ok || stream.session != req.Session || stream.channel != channel || stream.owner == "" {
			return "", nil, errors.New("debugging requires a bound MCP session")
		}
		if err := stream.lifetime.Err(); err != nil {
			return "", nil, err
		}
		// The SDK keeps context values but detaches RPC cancellation from
		// the GET. Cancel an in-flight bind or dbgs wait when that GET ends.
		stop := context.AfterFunc(stream.lifetime, cancel)
		context.AfterFunc(ctx, func() { stop() })
		owner = stream.owner
		invalidKey = stream.invalidKey
		extra = nil
		if stream.profileKey != "" {
			extra = &mcp.RequestExtra{Header: http.Header{profileKeyHeader: {stream.profileKey}}}
		}
	} else if extra != nil {
		keys := extra.Header.Values(profileKeyHeader)
		invalidKey = len(keys) > 1 || len(keys) == 1 && len(keys[0]) < 32
	}
	if invalidKey && strings.HasPrefix(req.Params.Name, "debug_measure_") {
		return "", nil, errors.New("expected one profile recovery key of at least 32 bytes")
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	return owner, extra, nil
}

func (d *localDebugger) watchDebugOwner(client *mcp.ServerSession, owner string, existing *dbgsSession, previousOwner string, cleanup func()) {
	if (existing == nil || d.owner != previousOwner) && d.session != nil {
		session := d.session
		go func(client *mcp.ServerSession) {
			_ = client.Wait()
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.session == session && d.owner == owner {
				if m := session.measure; m != nil && m.active && d.timer != nil {
					return
				}
				d.release()
				if cleanup != nil {
					cleanup()
				}
			}
		}(client)
	}
}

func (d *fileDebugger) call(ctx context.Context, req *mcp.CallToolRequest, route routeStamp) (*mcp.CallToolResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	name := req.Params.Name
	owner, extra, err := debugCaller(ctx, cancel, d.lane.name, req)
	if err != nil {
		return fileDebugResult(nil, err)
	}
	if d.staleBinding() {
		d.discardBinding()
		if name != "debug_attach" && name != "debug_status" {
			return fileDebugResult(nil, errors.New("consumer_changed"))
		}
	}
	// The receiving middleware may have admitted this call before it
	// queued behind another MCP session on d.mu.
	d.lane.mutex.Lock()
	current := route == d.lane.registration.route && route.current() && !d.lane.retired && !d.lane.parked
	d.lane.mutex.Unlock()
	if !current {
		return fileDebugResult(nil, errors.New("consumer_changed"))
	}
	if name == "debug_attach" && d.profiles.hasTransfer(d.lane.name) {
		return fileDebugResult(nil, errors.New("recover the active measurement first"))
	}
	if d.session == nil && (name == "debug_attach" || name == "debug_status") {
		if err := d.prepare(ctx, route); err != nil {
			d.removeBinding()
			if name == "debug_status" {
				return fileDebugResult(object{"available": false, "reason": err.Error()}, nil)
			}
			return fileDebugResult(nil, err)
		}
		defer func() {
			if d.session == nil {
				d.removeBinding()
			}
		}()
	}
	// On a redirected drive, the form can spend most of its timeout on
	// _debug_file_bind. Give dbgs its own budget under the same MCP request.
	ctx, finish := context.WithTimeout(ctx, fileDebugPhaseTimeout)
	defer finish()
	existing := d.session
	previousOwner := d.owner
	scope := d.lane.name
	if d.profileConfig.ShareFileProfiles && strings.HasPrefix(name, "debug_measure_") {
		if key := profileKey(extra); key != [32]byte{} {
			scope, err = d.sharedProfileScope(ctx, owner, name, key)
			if err != nil {
				return fileDebugResult(nil, err)
			}
			if name == "debug_measure_recover" && d.session == nil {
				// debug_status confirmed the original target. Fence
				// the resumed direct dbgs session with that same registration.
				p := d.profileTarget
				d.lane.mutex.Lock()
				d.binding = &fileDebugBinding{epoch: p.epoch, route: p.lease.stamp(), lease: p.lease}
				d.binding.lifetime, d.binding.cancel = context.WithCancel(context.Background())
				d.lane.mutex.Unlock()
				d.number = p.number
				defer func() {
					if d.session == nil {
						d.removeBinding()
					}
				}()
			}
		}
	}
	var value any
	if name == "debug_status" && d.session == nil && d.transferRoute != nil && d.profiles.hasTransfer(d.lane.name) {
		route := profileRoute{channel: d.lane.name, lease: d.binding.lease, config: d.profileConfig, number: d.number}
		value = d.profiles.pendingStatus(ctx, route, profileKey(extra), req.Params.Arguments, d.pinProfileTarget)
	} else {
		value, err = d.callBound(ctx, owner, d.number, scope, name, req.Params.Arguments, extra)
	}
	if d.binding == nil && scope != d.lane.name && !d.validProfileTarget(d.profileTarget, false) {
		return fileDebugResult(nil, errors.New("consumer_changed"))
	}
	if d.staleBinding() {
		d.discardBinding()
		return fileDebugResult(nil, errors.New("consumer_changed"))
	}
	if status, ok := value.(object); ok && name == "debug_status" {
		if d.endpoint.port != 0 {
			status["infobase_alias"] = d.client.alias
			status["session_number"] = d.number
		}
		if d.profiles == nil {
			status["profiles_available"] = false
			status["profiles_reason"] = "profile journal unavailable"
		} else if key := profileKey(extra); d.profileConfig.ShareFileProfiles && key != [32]byte{} && status["available"] == true {
			if _, err := d.sharedProfileScope(ctx, owner, name, key); err != nil {
				status["profiles_available"] = false
				status["profiles_reason"] = err.Error()
			}
		}
	}
	d.watchDebugOwner(req.Session, owner, existing, previousOwner, d.removeBinding)
	if existing != nil && d.session == nil {
		d.removeBinding()
	}
	return fileDebugResult(value, err)
}

func fileDebugResult(value any, callErr error) (*mcp.CallToolResult, error) {
	if callErr != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{
			&mcp.TextContent{Text: callErr.Error()},
		}}, nil
	}
	part, err := textPart(value)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{part}, StructuredContent: value}, nil
}

func (d *fileDebugger) mount(server *toolRegistration) {
	d.lane.mutex.Lock()
	route := d.lane.registration.route
	d.lane.mutex.Unlock()
	mountDebugTools(server, d.endpoint.port != 0, true, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return d.call(ctx, req, route)
	})
}

func debugTools(clusterServer, profiles bool) []*mcp.Tool {
	var tools []*mcp.Tool
	if profiles {
		tools = append(measureTools(), profileTools()...)
	}
	for _, item := range embeddedDebugCatalog(clusterServer)["tools"].([]object) {
		tools = append(tools, &mcp.Tool{Name: item["name"].(string), Description: item["description"].(string),
			InputSchema: item["inputSchema"]})
	}
	return tools
}

func mountDebugTools(server *toolRegistration, clusterServer, profiles bool, call mcp.ToolHandler) {
	// Reject malformed calls before a file binding, target probe or recovery.
	checked := func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if err := validateDebugArguments(req.Params.Name, req.Params.Arguments, clusterServer); err != nil {
			return fileDebugResult(nil, err)
		}
		return call(ctx, req)
	}
	for _, tool := range debugTools(clusterServer, profiles) {
		server.AddTool(tool, checked)
	}
}
