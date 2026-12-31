package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type localDebugger struct {
	registry        *channelRegistry
	monitor         *proxyMonitor
	localJournal    *localJournalBinding
	embeddedJournal embeddedJournal
	client          dbgsClient
	mu              sync.Mutex
	owner           string
	session         *dbgsSession
	breakpoint      debugBreakpoint
	frames          []dbgsFrame

	// A measurement belongs to the attached target. Both transports use
	// the same timer and journal, but give saved profiles different scopes.
	profiles       *profileStore
	profileChannel string
	timer          *time.Timer
	recovery       [32]byte
	onTimeout      func()
	transferRoute  func() (profileRoute, bool)
	transfer       *profileTransfer
	parked         *profileTransfer
}

const (
	debugFileServerTarget    = "ServerEmulation"
	debugClusterServerTarget = "Server"
)

type debugTargetOptions struct {
	TargetType string `json:"target_type,omitempty" jsonschema:"Use ServerEmulation for server code in a file infobase. Omit for client code."`
}

func (o debugTargetOptions) validate(clusterServer bool) error {
	switch o.TargetType {
	case "", debugFileServerTarget:
		return nil
	case debugClusterServerTarget:
		if clusterServer {
			return nil
		}
		return errors.New("target_type Server requires a client-server base and a dbgs address in its RDP channel profile")
	}
	return errors.New("target_type must be Server, ServerEmulation or omitted")
}

type debugBreakpoint struct {
	ObjectID string `json:"object_id" jsonschema:"UUID of a common module in the main configuration"`
	Line     int    `json:"line" jsonschema:"Executable line in the module, starting at 1"`
}

type debugStop struct {
	TargetID   string    `json:"target_id"`
	Frame      dbgsFrame `json:"frame"`
	Breakpoint bool      `json:"configured_breakpoint"`
}

type debugStack struct {
	Frames []dbgsFrame `json:"frames"`
}

type debugLocals struct {
	Frame     dbgsFrame       `json:"frame"`
	Variables []debugVariable `json:"variables"`
	Delivery  string          `json:"delivery"`
}

type debugOK struct {
	Success bool `json:"success"`
}

func newLocalDebugger(port int) *localDebugger {
	return &localDebugger{client: newDBGSClient(port)}
}

func (d *localDebugger) handler(lifetime context.Context) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "1C MCP Toolkit Debug Prototype", Version: "0.1.0"}, nil)
	server.AddReceivingMiddleware(d.localJournalMiddleware)
	addDebugTool(lifetime, server, d, "debug_attach", "Attach to the only local client or its file-mode server context.", d.attach)
	addDebugTool(lifetime, server, d, "debug_set_breakpoint", "Replace the breakpoint in a common module of the main configuration.", d.setBreakpoint)
	addDebugTool(lifetime, server, d, "debug_wait_for_stop", "Wait up to 20 seconds for the attached target to stop.", d.waitForStop)
	addDebugTool(lifetime, server, d, "debug_get_call_stack", "Read the stopped call stack, with the innermost frame first.", d.callStack)
	addDebugTool(lifetime, server, d, "debug_get_variables", "Read local variables of the stopped frame.", d.variables)
	addDebugTool(lifetime, server, d, "debug_continue", "Resume the stopped target.", d.resume)
	addDebugTool(lifetime, server, d, "debug_clear_breakpoint", "Remove the prototype's breakpoint.", d.clearBreakpoint)
	addDebugTool(lifetime, server, d, "debug_detach", "Remove the breakpoint, resume the target if stopped, and detach.", d.detach)
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{JSONResponse: true, SessionTimeout: 5 * time.Minute})
}

func addDebugTool[In, Out any](
	lifetime context.Context, server *mcp.Server, d *localDebugger, name, description string,
	run func(context.Context, *mcp.ServerSession, In) (Out, error),
) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, req *mcp.CallToolRequest, args In) (*mcp.CallToolResult, Out, error) {
			d.mu.Lock()
			defer d.mu.Unlock()
			var empty Out
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			stop := context.AfterFunc(lifetime, cancel)
			defer stop()
			if err := ctx.Err(); err != nil {
				return nil, empty, err
			}
			if name != "debug_attach" && d.owner != req.Session.ID() {
				return nil, empty, errors.New("attach from this MCP session first")
			}
			if d.session != nil && d.owner == req.Session.ID() {
				d.beginLocalCall(ctx, d.localJournal)
			}
			result, err := run(ctx, req.Session, args)
			return nil, result, err
		})
}

func (d *localDebugger) attach(ctx context.Context, owner *mcp.ServerSession, options debugTargetOptions) (dbgsTarget, error) {
	existing := d.session
	target, err := d.attachFor(ctx, owner.ID(), 0, options)
	if err != nil || existing == d.session {
		return target, err
	}
	s := d.session
	d.localJournal = d.matchLocalJournal(target)
	d.beginLocalCall(ctx, d.localJournal)
	go func() {
		_ = owner.Wait()
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.session == s {
			d.release()
		}
	}()
	return target, nil
}

func (d *localDebugger) attachFor(ctx context.Context, owner string, number int, options debugTargetOptions) (dbgsTarget, error) {
	if err := options.validate(d.client.clusterServer); err != nil {
		return dbgsTarget{}, err
	}
	if d.session != nil {
		if d.owner != owner {
			return dbgsTarget{}, errors.New("another MCP session owns the debugger")
		}
		attachedType := d.session.target.Type
		if attachedType == "Client" || attachedType == "ManagedClient" {
			attachedType = ""
		}
		if options.TargetType != attachedType {
			return dbgsTarget{}, errors.New("detach before attaching to a different debug target type")
		}
		return d.session.target, nil
	}
	s := &dbgsSession{client: d.client, debugger: uuid.NewString()}
	if err := s.command(ctx, "attachDebugUI", "<options><foregroundAbility>true</foregroundAbility></options>"); err != nil {
		return dbgsTarget{}, err
	}
	var attached bool
	defer func() {
		if !attached {
			s.closeUI()
		}
	}()
	target, err := s.findTarget(ctx, number, options)
	if err != nil {
		return dbgsTarget{}, err
	}
	s.target = target
	if err := s.attachTarget(ctx); err != nil {
		return dbgsTarget{}, err
	}
	d.owner, d.session, attached = owner, s, true
	return s.target, nil
}

func (s *dbgsSession) closeUI() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.command(ctx, "detachDebugUI", ""); err != nil {
		log.Printf("dbgs detach: %v", err)
	}
}

func (s *dbgsSession) findTarget(ctx context.Context, number int, options debugTargetOptions) (dbgsTarget, error) {
	targets, err := s.targets(ctx)
	if err != nil {
		return dbgsTarget{}, err
	}
	var selected []dbgsTarget
	for _, target := range targets {
		if s.client.clusterServer && !strings.EqualFold(target.Alias, s.client.alias) {
			continue
		}
		if (target.Type == "Client" || target.Type == "ManagedClient") && (number == 0 || target.Number == number) {
			selected = append(selected, target)
		}
	}
	if len(selected) != 1 {
		return dbgsTarget{}, fmt.Errorf("expected exactly one client debug target for session %d, found %d", number, len(selected))
	}
	target := selected[0]
	if s.client.checkClient != nil {
		if err := s.client.checkClient(target); err != nil {
			return dbgsTarget{}, err
		}
	}
	if options.TargetType != "" {
		sessionID, sessionErr := uuid.Parse(target.SessionID)
		baseID, baseErr := uuid.Parse(target.BaseID)
		if sessionErr != nil || baseErr != nil || sessionID == uuid.Nil || baseID == uuid.Nil {
			return dbgsTarget{}, errors.New("client debug target did not report valid session and infobase IDs")
		}
		selected = selected[:0]
		for _, candidate := range targets {
			if candidate.Type == options.TargetType && candidate.Number == target.Number &&
				(!s.client.clusterServer || strings.EqualFold(candidate.Alias, s.client.alias)) &&
				strings.EqualFold(candidate.SessionID, target.SessionID) && strings.EqualFold(candidate.BaseID, target.BaseID) {
				selected = append(selected, candidate)
			}
		}
		if len(selected) != 1 {
			return dbgsTarget{}, fmt.Errorf("expected exactly one %s debug target for session %d, found %d", options.TargetType, target.Number, len(selected))
		}
		target = selected[0]
	}
	id, err := uuid.Parse(target.ID)
	if err != nil || id == uuid.Nil {
		return dbgsTarget{}, errors.New("dbgs returned an invalid target ID")
	}
	target.ID = id.String()
	return target, nil
}

func (d *localDebugger) setBreakpoint(ctx context.Context, _ *mcp.ServerSession, bp debugBreakpoint) (debugBreakpoint, error) {
	id, err := uuid.Parse(bp.ObjectID)
	if err != nil || id == uuid.Nil || bp.Line < 1 {
		return debugBreakpoint{}, errors.New("provide a common module UUID and a positive line")
	}
	bp.ObjectID = id.String()
	if err := d.session.setBreakpoint(ctx, bp.ObjectID, bp.Line); err != nil {
		return debugBreakpoint{}, err
	}
	d.breakpoint = bp
	return bp, nil
}

func (d *localDebugger) waitForStop(ctx context.Context, _ *mcp.ServerSession, _ struct{}) (debugStop, error) {
	if len(d.frames) == 0 {
		event, err := d.waitEvent(ctx, func(event dbgsEvent) bool {
			return event.Kind == "callStackFormed" && len(event.Frames) > 0
		})
		if err != nil {
			return debugStop{}, err
		}
		d.frames = event.Frames
		// dbgs sends the outermost frame first.
		slices.Reverse(d.frames)
	}
	frame := d.frames[0]
	return debugStop{
		TargetID: d.session.target.ID, Frame: frame,
		Breakpoint: strings.EqualFold(d.breakpoint.ObjectID, frame.Module.ObjectID) && d.breakpoint.Line == frame.Line,
	}, nil
}

func (d *localDebugger) callStack(_ context.Context, _ *mcp.ServerSession, _ struct{}) (debugStack, error) {
	if len(d.frames) == 0 {
		return debugStack{}, errors.New("no stopped call stack")
	}
	return debugStack{Frames: d.frames}, nil
}

func (d *localDebugger) variables(ctx context.Context, _ *mcp.ServerSession, _ struct{}) (debugLocals, error) {
	if len(d.frames) == 0 {
		return debugLocals{}, errors.New("no stopped frame")
	}
	id := uuid.NewString()
	evaluation, err := d.session.evaluateLocals(ctx, id)
	if err != nil {
		return debugLocals{}, err
	}
	delivery := "response"
	if evaluation.ID == "" {
		event, err := d.waitEvent(ctx, func(event dbgsEvent) bool {
			return event.Kind == "exprEvaluated" && event.Evaluation.ID == id
		})
		if err != nil {
			return debugLocals{}, err
		}
		evaluation, delivery = event.Evaluation, "event"
	}
	if evaluation.ID != id {
		return debugLocals{}, errors.New("dbgs returned a different evaluation ID")
	}
	variables, err := evaluation.locals()
	if err != nil {
		return debugLocals{}, err
	}
	return debugLocals{Frame: d.frames[0], Variables: variables, Delivery: delivery}, nil
}

func (d *localDebugger) waitEvent(ctx context.Context, match func(dbgsEvent) bool) (dbgsEvent, error) {
	for {
		events, err := d.session.ping(ctx)
		if err != nil {
			return dbgsEvent{}, err
		}
		for _, event := range events {
			if !strings.EqualFold(event.Target.ID, d.session.target.ID) {
				continue
			}
			if event.Kind == "targetQuit" || event.Kind == "DBGUIExtCmdInfoQuit" {
				d.frames = nil
				return dbgsEvent{}, errors.New("the debug target closed")
			}
			if match(event) {
				return event, nil
			}
		}
		select {
		case <-ctx.Done():
			return dbgsEvent{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (d *localDebugger) resume(ctx context.Context, _ *mcp.ServerSession, _ struct{}) (debugOK, error) {
	if len(d.frames) == 0 {
		return debugOK{}, errors.New("no stopped target to continue")
	}
	if err := d.session.resume(ctx); err != nil {
		return debugOK{}, err
	}
	d.frames = nil
	return debugOK{Success: true}, nil
}

func (d *localDebugger) clearBreakpoint(ctx context.Context, _ *mcp.ServerSession, _ struct{}) (debugOK, error) {
	if err := d.session.command(ctx, "setBreakpoints", "<bpWorkspace></bpWorkspace>"); err != nil {
		return debugOK{}, err
	}
	d.breakpoint = debugBreakpoint{}
	return debugOK{Success: true}, nil
}

func (d *localDebugger) detach(ctx context.Context, _ *mcp.ServerSession, _ struct{}) (debugOK, error) {
	var measureErr error
	if m := d.session.measure; m != nil && m.active {
		measureErr = d.session.setMeasure(ctx, uuid.Nil.String())
		if measureErr == nil {
			m.active = false
		}
	}
	_, breakErr := d.clearBreakpoint(ctx, nil, struct{}{})
	var runErr error
	if len(d.frames) > 0 {
		_, runErr = d.resume(ctx, nil, struct{}{})
	}
	if err := d.session.command(ctx, "detachDebugUI", ""); err != nil {
		return debugOK{}, errors.Join(measureErr, breakErr, runErr, err)
	}
	d.owner, d.session, d.frames = "", nil, nil
	d.localJournal = nil
	d.breakpoint = debugBreakpoint{}
	if err := errors.Join(measureErr, breakErr, runErr); err != nil {
		return debugOK{}, fmt.Errorf("detached with warnings: %w", err)
	}
	return debugOK{Success: true}, nil
}

// release is also called when the MCP session expires or the proxy shuts down.
func (d *localDebugger) release() {
	if d.session == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if _, err := d.detach(ctx, nil, struct{}{}); err != nil {
		log.Printf("debug detach cleanup: %v", err)
		d.owner, d.session, d.frames = "", nil, nil
		d.breakpoint = debugBreakpoint{}
	}
}

func (d *localDebugger) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.parkMeasurement() {
		d.client.http.CloseIdleConnections()
		return
	}
	d.finishProfile("shutdown")
	d.release()
	d.client.http.CloseIdleConnections()
}
