package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed catalog.json
var catalogJSON []byte

const proxyVersion = "0.2.0"

type definition struct {
	Name              string
	Scope             string
	Description       string
	ServerDescription string
	InputSchema       json.RawMessage
	OutputSchema      json.RawMessage
	ValidationSchema  *jsonschema.Schema
	compiled          *jsonschema.Resolved
	hostInput         *jsonschema.Schema
}

func loadCatalog() (map[string]*definition, error) {
	var definitions []*definition
	if err := json.Unmarshal(catalogJSON, &definitions); err != nil {
		return nil, err
	}
	index := make(map[string]*definition, len(definitions))
	for _, d := range definitions {
		if d == nil || d.Name == "" {
			return nil, errors.New("missing catalog name")
		}
		if index[d.Name] != nil || discoveryTool(d.Name) || d.Name == "get_operation_by_request_id" {
			return nil, fmt.Errorf("duplicate or reserved catalog name %q", d.Name)
		}
		if d.ValidationSchema == nil {
			if err := json.Unmarshal(d.InputSchema, &d.ValidationSchema); err != nil {
				return nil, fmt.Errorf("%s: %w", d.Name, err)
			}
			if d.ValidationSchema == nil {
				return nil, fmt.Errorf("%s: missing input schema", d.Name)
			}
		}
		var err error
		d.compiled, err = d.ValidationSchema.Resolve(nil)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", d.Name, err)
		}
		if d.Name == "execute_code" {
			if err := json.Unmarshal(d.InputSchema, &d.hostInput); err != nil {
				return nil, err
			}
			d.hostInput.Properties["execution_context"].Enum = []any{"server"}
		}
		index[d.Name] = d
	}
	return index, nil
}

func failure(code string) object { return object{"success": false, "error": code} }

// jsonschema-go v0.4 validates JSON types via reflection. Use native numbers
// only for validation and preserve the exact original decimal on the 1C wire.
func schemaInstance(v any) any {
	switch value := v.(type) {
	case json.Number:
		if i, err := value.Int64(); err == nil {
			return i
		}
		if f, err := value.Float64(); err == nil {
			return f
		}
		return value
	case map[string]any:
		out := make(object, len(value))
		for k, item := range value {
			out[k] = schemaInstance(item)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = schemaInstance(item)
		}
		return out
	default:
		return v
	}
}
func (d *definition) prepare(args object) object {
	// Preserve null-as-omitted only for legacy tools. New form reads
	// must reject invalid properties before any normalisation.
	if d.Scope != "form_read" && d.Scope != "diagnostic" {
		for key, v := range args {
			if v == nil {
				delete(args, key)
			}
		}
	}
	if err := d.compiled.Validate(schemaInstance(args)); err != nil {
		if d.Scope == "diagnostic" {
			return failure("invalid_params")
		}
		return failure("invalid_params: " + err.Error())
	}
	for key, s := range d.ValidationSchema.Properties {
		if _, ok := args[key]; !ok && len(s.Default) > 0 {
			var v any
			decoder := json.NewDecoder(bytes.NewReader(s.Default))
			decoder.UseNumber()
			if err := decoder.Decode(&v); err != nil {
				return failure("invalid_params")
			}
			if v != nil {
				args[key] = v
			}
		}
	}
	if err := normalize(d.Name, args); err != nil {
		return failure("invalid_params: " + err.Error())
	}
	if d.Name == "get_screenshot" {
		if args["form_name"] != nil && args["link"] != nil || args["page_name"] != nil && args["form_name"] == nil && args["link"] == nil || args["target"] != nil && (args["form_name"] != nil || args["link"] != nil || args["page_name"] != nil) {
			return failure("invalid_params: incompatible screenshot selectors")
		}
	}
	return nil
}

func (d *definition) execute(ctx context.Context, l *lane, j *journal, args object) (object, error) {
	if args == nil {
		args = object{}
	}
	if invalid := d.prepare(args); invalid != nil {
		return invalid, nil
	}
	switch d.Name {
	case "get_operation":
		if j == nil || j.db == nil {
			return failure("operation_store_unavailable"), nil
		}
		id := args["operation_id"].(string)
		out, err := j.snapshotContext(ctx, l.name, id)
		if err == nil && out["error"] == "operation_not_found" {
			if r, _ := ctx.Value(protectedReader{}).(*dvcRoute); r != nil && r.name == l.name {
				return r.snapshotContext(ctx, id), nil
			}
		}
		return out, err
	case "execute_code", "execute_code_operation":
		code := strings.TrimSpace(args["code"].(string))
		if code == "" {
			return failure("invalid_params"), nil
		}
		args["code"] = code
		if d.Name == "execute_code_operation" {
			wait, ok := integer(args["wait_timeout_ms"])
			if !ok {
				return failure("invalid_wait_timeout"), nil
			}
			if j == nil || j.db == nil {
				return failure("operation_store_unavailable"), nil
			}
			return j.submit(ctx, l, lookupArgs{RequestID: args["request_id"].(string), Code: code, ExecutionContext: args["execution_context"].(string), WaitTimeoutMS: int(wait)})
		}
	case "execute_query":
		if t := traceFrom(ctx); t != nil && t.details {
			if limit, ok := integer(args["limit"]); ok {
				t.limit = &limit
			}
		}
		if strings.TrimSpace(args["query"].(string)) == "" {
			return failure("invalid_params"), nil
		}
		if args["params"] == nil {
			args["params"] = object{}
		}
	case "set_approval_mode":
		if args["mode"] == "session_allow" {
			return failure("Для разрешения на весь сеанс выберите режим в форме обработки 1С."), nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, startBudget)
	defer cancel()
	cmd := &job{trace: traceFrom(ctx), id: uuid.NewString(), tool: d.Name, args: args, done: make(chan object, 1)}
	if reason := l.admit(cmd); reason != "" {
		l.refused("", reason)
		return failure(reason), nil
	}
	return l.send(ctx, cmd)
}

// Only format the client copy after the wire receipt and its timing
// have been recorded. Status lookups retain the original result.
func formatExecutionTime(out object) {
	if ms, ok := out["execution_ms"]; ok {
		out["diagnostics"] = object{"execution_ms": ms}
		delete(out, "execution_ms")
	}
}

func textPart(v any) (*mcp.TextContent, error) {
	b, err := json.Marshal(v)
	return &mcp.TextContent{Text: string(b)}, err
}

func asMCP(name string, out object) (*mcp.CallToolResult, error) {
	if name == "get_screenshot" && out["success"] == true {
		encoded, _ := out["image_base64"].(string)
		if encoded != "" {
			img, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				return nil, errors.New("invalid screenshot data from 1C")
			}
			mime, _ := out["mime_type"].(string)
			if mime == "" {
				mime = "image/png"
			}
			parts := []mcp.Content{&mcp.ImageContent{MIMEType: mime, Data: img}}
			picture := object{"type": "image", "data": encoded, "mimeType": mime, "annotations": nil, "_meta": nil}
			blocks := []object{picture}
			add := func(v any) {
				t, _ := textPart(v)
				parts = append(parts, t)
				blocks = append(blocks, object{"type": "text", "text": t.Text, "annotations": nil, "_meta": nil})
			}
			if v := out["window_rect"]; v != nil {
				add(v)
				if v := out["grid_coords"]; v != nil {
					add(v)
				}
				if out["overlays"] != nil {
					layers := object{}
					for _, k := range []string{"overlays", "capture_complete", "overlay_failures", "foreground_window"} {
						if v := out[k]; v != nil {
							layers[k] = v
						}
					}
					add(layers)
				}
			}
			if base, ok := out["base"]; ok {
				add(object{"base": base})
			}
			var result any = picture
			if len(blocks) > 1 {
				result = blocks
			}
			return &mcp.CallToolResult{Content: parts, StructuredContent: object{"result": result}}, nil
		}
	}
	t, err := textPart(out)
	return &mcp.CallToolResult{Content: []mcp.Content{t}, StructuredContent: object{"result": out}}, err
}

// The next poll may come from any live form on the channel. Require all of them
// to advertise the read. The EPF checks its own permissions again on dispatch.
func (l *lane) diagnosticAvailableLocked(d *definition, now time.Time) bool {
	if d == nil || d.Scope != "diagnostic" {
		return true
	}
	if l.host != nil || l.hostReleased || l.retired || l.parked {
		return false
	}
	capability := "diag_" + d.Name
	found := false
	if l.fileChannel {
		for _, f := range l.visibleFormsLocked() {
			if f.fresh(now) {
				if f.Version != 1 || !slices.Contains(f.Capabilities, capability) {
					return false
				}
				found = true
			}
		}
	} else if l.registration.database != "" {
		for _, f := range l.registration.forms {
			if now.Sub(f.seen) < registrationTTL {
				if f.report.version != 1 || !slices.Contains(f.report.capabilities, capability) {
					return false
				}
				found = true
			}
		}
	} else {
		return now.Sub(l.httpDetails.seen) < registrationTTL && l.httpReport.version == 1 &&
			slices.Contains(l.httpReport.capabilities, capability)
	}
	return found
}

func toolServer(l *lane, j *journal, index map[string]*definition, overview *channelDirectory) *mcp.Server {
	return toolServerWithDebugger(l, j, index, overview, nil)
}

func toolServerWithDebugger(l *lane, j *journal, index map[string]*definition, overview *channelDirectory, debugger *fileDebugger) *mcp.Server {
	l.mutex.Lock()
	stamp := l.registration.route
	direct := l.httpDebug
	l.mutex.Unlock()
	server := newToolRegistration("http")
	if l.fileChannel {
		server.publication.Mode = "file"
	}
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if call, ok := req.(*mcp.CallToolRequest); ok && method == "tools/call" && call.Params != nil {
				name := call.Params.Name
				diagnostic := name == "get_channel_status" || name == "list_channels"
				l.mutex.Lock()
				valid := diagnostic || !l.retired && !l.parked && !l.hostReleased && stamp == l.registration.route && stamp.current()
				if direct != nil && strings.HasPrefix(name, "debug_") {
					valid = valid && direct.validLocked()
				}
				allowed := (l.host == nil || l.host.tools[name]) && l.diagnosticAvailableLocked(index[name], time.Now())
				published := !l.hostReleased && allowed
				debug := valid && published && strings.HasPrefix(name, "debug_") && server.publication.contains(name)
				var sink debugSink
				if debug {
					sink = l.debugSinkLocked()
				}
				l.mutex.Unlock()
				if !valid {
					return asMCP(name, failure("consumer_changed"))
				}
				// A direct tools/call can skip tools/list. In particular,
				// status lookups have no 1C dispatch to enforce admission.
				if !diagnostic && !allowed {
					return asMCP(name, failure("tool_unavailable"))
				}
				if debug {
					return sink.observe(ctx, call, next)
				}
				if l.monitor != nil {
					return l.monitor.observe(ctx, l.name, nil, call, published && server.publication.contains(name), next)
				}
			}
			result, err := next(ctx, method, req)
			if method != "tools/list" || err != nil {
				return result, err
			}
			l.mutex.Lock()
			defer l.mutex.Unlock()
			now := time.Now()
			filtered := *result.(*mcp.ListToolsResult)
			filtered.Tools = make([]*mcp.Tool, 0, len(result.(*mcp.ListToolsResult).Tools))
			for _, tool := range result.(*mcp.ListToolsResult).Tools {
				if l.diagnosticAvailableLocked(index[tool.Name], now) {
					filtered.Tools = append(filtered.Tools, tool)
				}
			}
			result = &filtered
			if direct != nil && (!direct.validLocked() || !direct.freshLocked()) {
				visible := server.publication.filterHTTPDebug(direct.validLocked(), direct.freshLocked())
				list := *result.(*mcp.ListToolsResult)
				list.Tools = []*mcp.Tool{}
				for _, tool := range result.(*mcp.ListToolsResult).Tools {
					if visible.contains(tool.Name) {
						list.Tools = append(list.Tools, tool)
					}
				}
				result = &list
			}
			if l.host != nil || l.hostReleased {
				list := *result.(*mcp.ListToolsResult)
				list.Tools = []*mcp.Tool{}
				for _, tool := range result.(*mcp.ListToolsResult).Tools {
					if l.host != nil && l.host.tools[tool.Name] {
						entry := *tool
						d := index[tool.Name]
						if d.ServerDescription != "" {
							entry.Description = d.ServerDescription
						}
						if d.hostInput != nil {
							entry.InputSchema = d.hostInput
						}
						list.Tools = append(list.Tools, &entry)
					}
				}
				result = &list
			}
			if l.monitor != nil && !l.retired && !l.parked && stamp == l.registration.route && stamp.current() && direct == l.httpDebug {
				l.publication = server.publication
				l.catalogIndex = index
				l.publishLocked(true)
			}
			return result, nil
		}
	})
	diagnostics := map[string]string{
		"get_channel_status": "Состояние выбранного канала, формы и совместимость версий. Не обращается к 1С.",
		"list_channels":      "Доступные каналы GoProxy по базам. Показывает сведения из памяти, не переключает маршрут и не запускает команды 1С.",
	}
	if l.fileChannel {
		diagnostics["request_clock_probe"] = "Запросить новую пробу часов одной свободной формы файлового канала. Ожидание до 20 с, без выдачи прикладной команды."
	}
	for name, description := range diagnostics {
		server.AddTool(&mcp.Tool{
			Name: name, Description: description,
			InputSchema:  object{"type": "object", "properties": object{}, "additionalProperties": false},
			OutputSchema: discoverySchema(name, false),
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args object
			if len(req.Params.Arguments) > 0 && (json.Unmarshal(req.Params.Arguments, &args) != nil || args == nil || len(args) > 0) {
				return asMCP(name, failure("invalid_params"))
			}
			l.mutex.Lock()
			unavailable := l.host != nil || l.hostReleased || l.retired || l.parked
			l.mutex.Unlock()
			if unavailable {
				return asMCP(name, failure("tool_unavailable"))
			}
			if name == "list_channels" {
				return asMCP(name, overview.list(l))
			}
			if name == "request_clock_probe" {
				return asMCP(name, l.requestClock(ctx))
			}
			l.mutex.Lock()
			row := l.channelStatusLocked()
			l.enrichFormsLocked(row["instances"].([]object), time.Now(), false)
			l.mutex.Unlock()
			return asMCP(name, row)
		})
	}
	if index["execute_code_operation"] != nil && index["get_operation"] != nil {
		tool := operationLookupTool(index)
		server.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := object{}
			if raw := req.Params.Arguments; len(raw) != 0 && (!dvcJSON(raw) || dvcDecode(raw, &args) != nil) {
				return asMCP(tool.Name, failure("invalid_params"))
			}
			var route *dvcRoute
			if j != nil {
				route, _ = ctx.Value(protectedReader{}).(*dvcRoute)
			}
			out, err := lookupByRequestID(ctx, l.name, j, route, args)
			if err != nil {
				return nil, err
			}
			return asMCP(tool.Name, out)
		})
	}
	for _, d := range index {
		server.AddTool(&mcp.Tool{Name: d.Name, Description: d.Description, InputSchema: d.InputSchema, OutputSchema: d.OutputSchema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args object
			if len(req.Params.Arguments) > 0 {
				dec := json.NewDecoder(bytes.NewReader(req.Params.Arguments))
				dec.UseNumber()
				if err := dec.Decode(&args); err != nil {
					return nil, err
				}
			}
			out, err := d.execute(ctx, l, j, args)
			if err != nil {
				return nil, err
			}
			return asMCP(d.Name, out)
		})
	}
	if debugger != nil && debugger.lane == l {
		debugger.mount(server)
		server.publication.Mode = "file_debug"
	} else if direct != nil {
		mountDebugTools(server, false, direct.profiles != nil, direct.call)
		server.publication.Mode = "http_debug"
	}
	publication := server.finish()
	l.mutex.Lock()
	if !l.retired && !l.parked && stamp == l.registration.route && stamp.current() && direct == l.httpDebug {
		l.publication = publication
		l.catalogIndex = index
		l.publishLocked(false)
	}
	l.mutex.Unlock()
	return server.Server
}
