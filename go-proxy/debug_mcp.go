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
	client     dbgsClient
	mu         sync.Mutex
	owner      string
	session    *dbgsSession
	breakpoint debugBreakpoint
	frames     []dbgsFrame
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
	addDebugTool(lifetime, server, d, "debug_attach", "Attach to the only local debug client of the file infobase.", d.attach)
	addDebugTool(lifetime, server, d, "debug_set_breakpoint", "Replace the breakpoint in a common module of the main configuration.", d.setBreakpoint)
	addDebugTool(lifetime, server, d, "debug_wait_for_stop", "Wait up to 20 seconds for the attached client to stop.", d.waitForStop)
	addDebugTool(lifetime, server, d, "debug_get_call_stack", "Read the stopped call stack, with the innermost frame first.", d.callStack)
	addDebugTool(lifetime, server, d, "debug_get_variables", "Read local variables of the frame where the client stopped.", d.variables)
	addDebugTool(lifetime, server, d, "debug_continue", "Resume the stopped client.", d.resume)
	addDebugTool(lifetime, server, d, "debug_clear_breakpoint", "Remove the prototype's breakpoint.", d.clearBreakpoint)
	addDebugTool(lifetime, server, d, "debug_detach", "Remove the breakpoint, resume the client if stopped, and detach.", d.detach)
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
			result, err := run(ctx, req.Session, args)
			return nil, result, err
		})
}

func (d *localDebugger) attach(ctx context.Context, owner *mcp.ServerSession, _ struct{}) (dbgsTarget, error) {
	existing := d.session
	target, err := d.attachFor(ctx, owner.ID(), 0)
	if err != nil || existing == d.session {
		return target, err
	}
	s := d.session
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

func (d *localDebugger) attachFor(ctx context.Context, owner string, number int) (dbgsTarget, error) {
	if d.session != nil {
		if d.owner == owner {
			return d.session.target, nil
		}
		return dbgsTarget{}, errors.New("another MCP session owns the debugger")
	}
	s := &dbgsSession{client: d.client, debugger: uuid.NewString()}
	var attached bool
	defer func() {
		if !attached {
			s.closeUI()
		}
	}()
	if err := s.command(ctx, "attachDebugUI", "<options><foregroundAbility>true</foregroundAbility></options>"); err != nil {
		return dbgsTarget{}, err
	}
	target, err := s.findClient(ctx, number)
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

func (s *dbgsSession) findClient(ctx context.Context, number int) (dbgsTarget, error) {
	targets, err := s.targets(ctx)
	if err != nil {
		return dbgsTarget{}, err
	}
	var selected []dbgsTarget
	for _, target := range targets {
		if (target.Type == "Client" || target.Type == "ManagedClient") && (number == 0 || target.Number == number) {
			selected = append(selected, target)
		}
	}
	if len(selected) != 1 {
		return dbgsTarget{}, fmt.Errorf("expected exactly one client debug target for session %d, found %d", number, len(selected))
	}
	id, err := uuid.Parse(selected[0].ID)
	if err != nil || id == uuid.Nil {
		return dbgsTarget{}, errors.New("dbgs returned an invalid target ID")
	}
	selected[0].ID = id.String()
	return selected[0], nil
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
		// In the local client event dbgs sends the outermost frame first.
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
		return debugStack{}, errors.New("no stopped client call stack")
	}
	return debugStack{Frames: d.frames}, nil
}

func (d *localDebugger) variables(ctx context.Context, _ *mcp.ServerSession, _ struct{}) (debugLocals, error) {
	if len(d.frames) == 0 {
		return debugLocals{}, errors.New("no stopped client frame")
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
				return dbgsEvent{}, errors.New("the local debug client closed")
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
		return debugOK{}, errors.New("no stopped client to continue")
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
	_, breakErr := d.clearBreakpoint(ctx, nil, struct{}{})
	var runErr error
	if len(d.frames) > 0 {
		_, runErr = d.resume(ctx, nil, struct{}{})
	}
	if err := d.session.command(ctx, "detachDebugUI", ""); err != nil {
		return debugOK{}, errors.Join(breakErr, runErr, err)
	}
	d.owner, d.session, d.frames = "", nil, nil
	d.breakpoint = debugBreakpoint{}
	if err := errors.Join(breakErr, runErr); err != nil {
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
	d.release()
	d.client.http.CloseIdleConnections()
}
