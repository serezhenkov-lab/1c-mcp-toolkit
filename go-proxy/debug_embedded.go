package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

var embeddedDebugTools = []struct{ name, description string }{
	{"debug_status", "Check debugging availability for this 1C session and target type."},
	{"debug_attach", "Attach to the selected debug target of this 1C session."},
	{"debug_set_breakpoint", "Set a breakpoint in a common module of the main configuration."},
	{"debug_wait_for_stop", "Wait up to 20 seconds for the attached target to stop."},
	{"debug_get_call_stack", "Read the stopped call stack with the innermost frame first."},
	{"debug_get_variables", "Read local variables of the stopped frame."},
	{"debug_continue", "Continue the stopped target."},
	{"debug_clear_breakpoint", "Remove the breakpoint."},
	{"debug_detach", "Remove the breakpoint, resume the target if stopped, and detach."},
}

func embeddedDebugCatalog(clusterServer bool) object {
	targetTypes := []string{debugFileServerTarget}
	if clusterServer {
		targetTypes = append(targetTypes, debugClusterServerTarget)
	}
	tools := make([]object, 0, len(embeddedDebugTools))
	for _, t := range embeddedDebugTools {
		schema := object{"type": "object", "additionalProperties": false, "properties": object{}}
		if t.name == "debug_set_breakpoint" {
			schema["properties"] = object{"object_id": object{"type": "string", "format": "uuid"}, "line": object{"type": "integer", "minimum": 1}}
			schema["required"] = []string{"object_id", "line"}
		}
		if t.name == "debug_status" || t.name == "debug_attach" {
			schema["properties"] = object{"target_type": object{
				"type": "string", "enum": targetTypes,
				"description": "Select the server context. Omit for client code.",
			}}
		}
		tools = append(tools, object{"name": t.name, "description": t.description, "inputSchema": schema})
	}
	return object{"tools": tools}
}

const embeddedDebugOwnerPrefix = "embedded:"

func (d *localDebugger) embeddedHTTP(lifetime context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(w, 200, embeddedDebugCatalog(false))
			return
		}
		number, err := strconv.Atoi(r.Header.Get("X-Toolkit-Debug-Session"))
		binding, bindErr := uuid.Parse(r.Header.Get("X-Toolkit-Debug-Binding"))
		session := r.Header.Get("Mcp-Session-Id")
		if err != nil || number < 1 || bindErr != nil || binding == uuid.Nil || len(session) > 128 {
			http.Error(w, "invalid embedded debugger binding", 400)
			return
		}
		prefix := embeddedDebugOwnerPrefix + binding.String() + ":"
		owner := prefix + session
		if r.Method == http.MethodDelete {
			d.mu.Lock()
			defer d.mu.Unlock()
			if (session == "" && strings.HasPrefix(d.owner, prefix)) || d.owner == owner {
				d.release()
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost || session == "" {
			http.Error(w, "embedded MCP session required", 400)
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&request); err != nil || request.Method != "tools/call" || len(request.ID) == 0 {
			http.Error(w, "invalid debug tool call", 400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		stop := context.AfterFunc(lifetime, cancel)
		defer stop()
		d.mu.Lock()
		defer d.mu.Unlock()
		val, callErr := d.callEmbedded(ctx, owner, number, request.Params.Name, request.Params.Arguments)
		result := object{}
		if callErr == nil {
			part, err := textPart(val)
			if err != nil {
				http.Error(w, "serialize debug result", 500)
				return
			}
			result["structuredContent"] = val
			result["content"] = []object{{"type": "text", "text": part.Text}}
		} else {
			result["isError"] = true
			result["content"] = []object{{"type": "text", "text": callErr.Error()}}
		}
		writeJSON(w, 200, object{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}
}

func (d *localDebugger) callEmbedded(ctx context.Context, owner string, number int, name string, args json.RawMessage) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name == "debug_status" || name == "debug_attach" {
		var options debugTargetOptions
		if len(args) > 0 {
			decoder := json.NewDecoder(bytes.NewReader(args))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&options); err != nil {
				return nil, errors.New("expected optional target_type")
			}
		}
		if name == "debug_status" {
			if err := options.validate(d.client.clusterServer); err != nil {
				return nil, err
			}
			return d.embeddedStatus(ctx, owner, number, options), nil
		}
		return d.attachFor(ctx, owner, number, options)
	}
	if d.session == nil || d.owner != owner || d.session.target.Number != number {
		return nil, errors.New("attach from this embedded MCP session first")
	}
	switch name {
	case "debug_set_breakpoint":
		var bp debugBreakpoint
		decoder := json.NewDecoder(bytes.NewReader(args))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&bp); err != nil {
			return nil, errors.New("expected a common module object_id and line")
		}
		return d.setBreakpoint(ctx, nil, bp)
	case "debug_wait_for_stop":
		return d.waitForStop(ctx, nil, struct{}{})
	case "debug_get_call_stack":
		return d.callStack(ctx, nil, struct{}{})
	case "debug_get_variables":
		return d.variables(ctx, nil, struct{}{})
	case "debug_continue":
		return d.resume(ctx, nil, struct{}{})
	case "debug_clear_breakpoint":
		return d.clearBreakpoint(ctx, nil, struct{}{})
	case "debug_detach":
		return d.detach(ctx, nil, struct{}{})
	}
	return nil, errors.New("unknown debug tool")
}

func (d *localDebugger) embeddedStatus(ctx context.Context, owner string, number int, options debugTargetOptions) object {
	if d.session != nil {
		if d.owner == owner && d.session.target.Number == number {
			if options.TargetType != "" && options.TargetType != d.session.target.Type {
				return object{"available": false, "session_number": number, "reason": "detach before selecting a different debug target type"}
			}
			return object{"available": true, "attached": true, "target": d.session.target}
		}
		return object{"available": false, "session_number": number, "reason": "another MCP session owns the debugger"}
	}
	s := &dbgsSession{client: d.client, debugger: uuid.NewString()}
	if err := s.command(ctx, "attachDebugUI", "<options><foregroundAbility>true</foregroundAbility></options>"); err != nil {
		return object{"available": false, "session_number": number, "reason": err.Error()}
	}
	defer s.closeUI()
	target, err := s.findTarget(ctx, number, options)
	if err != nil {
		return object{"available": false, "session_number": number, "reason": err.Error()}
	}
	return object{"available": true, "attached": false, "target": target}
}
