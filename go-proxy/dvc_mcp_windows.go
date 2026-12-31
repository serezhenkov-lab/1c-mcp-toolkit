package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Only local SDK clients need this credential. Never send it over DVC or
// include it in URLs, discovery, diagnostic replies or logs.
func dvcLocalToken(root, proxy, binding string) (string, error) {
	// A binding is immutable and unique in a profile. Never fall back to
	// the former shared mcp.token, even when upgrading an existing journal.
	if !dvcUUID(proxy) || !dvcUUID(binding) {
		return "", errors.New("invalid credential scope")
	}
	path := filepath.Join(root, "mcp-"+proxy+"-"+binding+".token")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		token := fmt.Sprintf("%x", randKey())
		_, err = f.WriteString(token)
		if e := f.Close(); err == nil {
			err = e
		}
		return token, err
	}
	if !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if err = plain(path, false); err != nil {
		return "", err
	}
	b, err := os.ReadFile(path)
	if err != nil || !databaseID.Match(b) {
		return "", errors.New("invalid local DVC credential")
	}
	return string(b), nil
}
func randKey() []byte { var b [32]byte; rand.Read(b[:]); return b[:] }

func (r *dvcRoute) status() object {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statusLocked()
}
func (r *dvcRoute) statusLocked() object {
	out := object{"success": true, "version": 1, "transport": "rdp_dvc", "channel": r.name, "link": r.linkLocked(), "can_dispatch": r.ready, "reason": r.reason}
	describeProxy(out)
	r.readinessLocked(out, time.Now())
	if id := r.reviewableLocked(); id != "" {
		out["reconciliation_operation_id"] = id
		out["action"] = "verify_previous_execution"
	}
	return out
}

func (r *dvcRoute) linkLocked() string {
	state := "offline"
	if r.active != nil {
		state = "online"
		if r.reason == "syncing" {
			state = "syncing"
		}
	}
	return state
}

// An SDK client opened while the form is offline may read history, but
// must reconnect before submitting work to a newly attached generation.
func (s *dvcSession) generation() string {
	if s == nil {
		return ""
	}
	return s.gen
}

func (r *dvcRoute) mcpHandler() http.Handler {
	base := r.mcpServer([]string{"execute_query", "get_metadata", "execute_code_operation", "get_operation", "get_operation_by_request_id", "get_channel_status", "list_channels"}, "")
	r.legacyPublication, r.publication = base.publication, base.publication
	return channelAdapterHandler(func(req *http.Request) *mcp.Server {
		r.mu.Lock()
		server, generation := base, r.active.generation()
		if s := r.active; s != nil && s.formServer != nil {
			server = s.formServer
		}
		r.mu.Unlock()
		if server == base && generation != "" {
			// A form is attached but has not confirmed Ready yet.
			return r.mcpServer(base.publication.Names, generation).Server
		}
		if isSSERequest(req) || req.URL.Path == "/mcp/message" {
			// The receiving guard belongs to one SSE stream, not the
			// streamable server shared by all clients of this route.
			return r.mcpServer(server.publication.Names, generation).Server
		}
		return server.Server
	}, r, false)
}

// Only the session loop installs a catalog. Build it outside the route
// lock and publish it atomically with the first confirmed Ready.
func (s *dvcSession) readyForCalls() {
	r := s.route
	if s.formServer != nil {
		r.setState("idle", "")
		return
	}
	names := slices.Clone(r.legacyPublication.Names)
	for _, name := range dvcExtendedReads {
		if slices.Contains(s.tools, name) {
			names = append(names, name)
		}
	}
	if s.directCode {
		names = append(names, "execute_code")
	}
	for _, name := range dvcControls {
		if slices.Contains(s.tools, name) {
			names = append(names, name)
		}
	}
	if s.debug != nil {
		names = append(names, "debug_status")
		if s.debug.profiles != nil {
			names = append(names, "debug_measure_list")
		}
	}
	server := r.mcpServer(names, s.gen)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resetting || r.active != s {
		return
	}
	r.setStateLocked("idle", "")
	s.formServer = server
	if len(names) != len(r.legacyPublication.Names) {
		r.publication = server.publication
		r.publishLocked(false)
	}
}

func (r *dvcRoute) mcpServer(names []string, generation string) *toolRegistration {
	server := newToolRegistration("dvc")
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if call, ok := req.(*mcp.CallToolRequest); ok && method == "tools/call" && call.Params != nil {
				known := server.publication.contains(call.Params.Name)
				if known && strings.HasPrefix(call.Params.Name, "debug_") {
					return r.debugSink(generation).observe(ctx, call, next)
				}
				if r.h.monitor != nil {
					return r.h.monitor.observe(ctx, r.name, r, call, known, next)
				}
			}
			result, err := next(ctx, method, req)
			if method == "tools/list" && err == nil {
				r.mu.Lock()
				defer r.mu.Unlock()
				// An SDK connection may survive a form reconnect. Never
				// attribute an obsolete catalog to the new generation.
				if !slices.Equal(r.publication.Names, server.publication.Names) || generation != r.active.generation() {
					return nil, errors.New("consumer_changed")
				}
				if r.h.monitor != nil {
					r.publishLocked(true)
				}
			}
			return result, err
		}
	})
	if slices.Contains(names, "debug_status") {
		mountDebugTools(server, false, slices.Contains(names, "debug_measure_list"), r.debugHandler(generation))
	}
	for _, name := range names {
		if strings.HasPrefix(name, "debug_") {
			continue
		}
		def := r.h.index[name]
		schema := object{"type": "object", "properties": object{}, "additionalProperties": false}
		var output any
		description := "Read the DVC channel status"
		if name == "list_channels" {
			output = discoverySchema(name, true)
			description = "Обзор выбранной привязки DVC в разрешённой области. Не перечисляет другие защищённые каналы и не обращается к 1С."
		}
		if name == "get_channel_status" {
			output = discoverySchema(name, true)
			description = "Статус канала DVC из памяти GoProxy. Связь с транспортом, контакт формы, допуск, база и доступные сведения о версиях. Данные о компьютере зависят от разрешений монитора."
		}
		if def != nil {
			// Decode into a fresh object: Unmarshal merges map keys. Keeping
			// the diagnostics schema here would silently ban extra properties
			// even when the shared validation allows them for legacy clients.
			schema = nil
			if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
				panic(err)
			}
			description = def.Description
			output = def.OutputSchema
		}
		if name == "execute_code" {
			description += "\nDVC accepts only code and execution_context. Each direct call creates a new operation. " +
				"Use the returned operation_id or request_id to check the result. Never retry after losing a response without reconciliation. " +
				"For retryable work use execute_code_operation with a stable request_id from the start."
		}
		if name == "set_approval_mode" {
			// This server is reachable only with the credential for this
			// binding. The ordinary HTTP/file publications remain restricted.
			schema["properties"].(object)["mode"] = def.ValidationSchema.Properties["mode"]
			description = "Set deny, ask or session_allow on the bound 1C form. session_allow permits dangerous operations for all clients of this form until disconnect. Only enable it at the user's explicit request."
		}
		if dvcExit(name) {
			schema["additionalProperties"] = false
			description = "Request " + name + " on the selected remote 1C form only when explicitly instructed. " +
				"Success confirms saved acceptance, not process exit or startup. Check the original operation and the remote session before any further action. " +
				"Never retry automatically. No remote launcher or credentials are returned."
		}
		if name == "get_operation" {
			// This route looks up only a single canonical, nonzero UUID.
			schema["additionalProperties"] = false
			id := schema["properties"].(object)["operation_id"].(object)
			id["format"] = "uuid"
			id["description"] = "Canonical nonzero operation UUID in lowercase"
		}
		if name == "execute_query" || name == "get_metadata" {
			schema["properties"].(object)["request_id"] = r.h.index["execute_code_operation"].ValidationSchema.Properties["request_id"]
		}
		tool := &mcp.Tool{Name: name, Description: description, InputSchema: schema, OutputSchema: output}
		if name == "get_operation_by_request_id" {
			tool = operationLookupTool(r.h.index)
		}
		server.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := object{}
			if raw := req.Params.Arguments; len(raw) != 0 && (!dvcJSON(raw) || dvcDecode(raw, &args) != nil || args == nil) {
				return asMCP(name, failure("invalid_params"))
			}
			return asMCP(name, r.invokeOn(ctx, name, args, generation))
		})
	}
	server.finish()
	return server
}

func (r *dvcRoute) snapshot(id string) object {
	return r.snapshotContext(context.Background(), id)
}

func (r *dvcRoute) snapshotContext(ctx context.Context, id string) object {
	var found int
	err := r.h.j.db.QueryRowContext(ctx, "SELECT 1 FROM dvc_delivery WHERE binding=? AND operation=?", r.binding, id).Scan(&found)
	if err == sql.ErrNoRows {
		return failure("operation_not_found")
	}
	if err != nil {
		return failure("operation_store_unavailable")
	}
	v, e := r.h.j.snapshotContext(ctx, r.name, id)
	if e != nil {
		return failure("operation_store_unavailable")
	}
	return v
}
func (r *dvcRoute) invoke(ctx context.Context, name string, args object) object {
	r.mu.Lock()
	generation := r.active.generation()
	r.mu.Unlock()
	return r.invokeOn(ctx, name, args, generation)
}

// Authorization is binding-specific. Even explicit wildcard discovery
// does not grant access to other DVC bindings. Do not copy raw status:
// it may include an operation awaiting reconciliation.
func (r *dvcRoute) directory() object {
	scope := r.h.discovery
	if scope != nil && !slices.Contains(scope, r.name) && !(len(scope) == 1 && scope[0] == "*") {
		return directoryResponse(0, nil, []object{})
	}
	r.mu.Lock()
	var seen time.Time
	count := 0
	if r.active != nil {
		seen, count = r.active.formSeen, 1
	}
	r.mu.Unlock()
	presence := formContact(seen, time.Now(), registrationTTL)
	if count == 0 {
		presence["state"] = "absent"
	}
	row := object{"name": r.name, "transport": "rdp_dvc", "registration": "binding", "session_count": count, "presence": presence}
	if r.db == "" {
		return directoryResponse(1, nil, []object{row})
	}
	return directoryResponse(1, map[string][]object{r.db: {row}}, []object{})
}

func (r *dvcRoute) invokeOn(ctx context.Context, name string, args object, generation string) object {
	if r.revoked.Load() {
		return failure("consumer_changed")
	}
	if name == "list_channels" {
		if len(args) != 0 {
			return failure("invalid_params")
		}
		return r.directory()
	}
	if name == "get_channel_status" {
		if len(args) != 0 {
			return failure("invalid_params")
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		row := r.statusLocked()
		forms := []object{}
		if r.active != nil {
			f := object{"fresh": row["form_contact"].(object)["state"] == "fresh", "version_known": r.active.monitorFields["epf_version"] != nil}
			for k, v := range r.active.monitorFields {
				f[k] = v
			}
			registrationTime(f, r.active.registered, time.Now())
			forms = append(forms, f)
		}
		row["instances"] = forms
		row["session_count"] = len(forms)
		row["last_transport"] = row["transport"]
		row["current_transport"] = nil
		if r.active != nil {
			row["current_transport"] = row["transport"]
		}
		row["database_id"] = r.db
		return row
	}
	if name == "get_operation_by_request_id" {
		out, err := lookupByRequestID(ctx, r.name, nil, r, args)
		if err != nil {
			return failure("operation_store_unavailable")
		}
		return out
	}
	if name == "get_operation" {
		id, _ := args["operation_id"].(string)
		if !dvcUUID(id) || len(args) != 1 {
			return failure("operation_not_found")
		}
		out := r.snapshotContext(ctx, id)
		if out["error"] == "operation_not_found" {
			j := r.linkedLocalJournalContext(ctx)
			if j == nil {
				return out
			}
			local, err := j.snapshotContext(ctx, r.name, id)
			if err != nil {
				return failure("operation_store_unavailable")
			}
			return local
		}
		return out
	}
	// Controls and direct code use durable receipts, with no caller-supplied
	// idempotency key or short wait. Never treat these calls as private reads.
	direct := name == "execute_code"
	control := slices.Contains(dvcControls, name)
	if direct || control {
		r.mu.Lock()
		session := r.active
		enabled := session != nil && session.formServer != nil && slices.Contains(session.tools, name) && (!direct || session.directCode)
		r.mu.Unlock()
		if generation != session.generation() {
			return failure("consumer_changed")
		}
		if !enabled {
			return failure("tool_unavailable")
		}
	}
	if control {
		if name == "set_approval_mode" {
			if len(args) != 1 || args["mode"] == nil {
				return failure("invalid_params")
			}
		} else if len(args) != 0 {
			return failure("invalid_params")
		}
		if invalid := r.h.index[name].prepare(args); invalid != nil {
			return invalid
		}
	}
	if direct {
		for field := range args {
			if field != "code" && field != "execution_context" {
				return failure("invalid_params")
			}
		}
		if invalid := r.h.index[name].prepare(args); invalid != nil {
			return invalid
		}
		args["code"] = strings.TrimSpace(args["code"].(string))
		if args["code"] == "" {
			return failure("invalid_params")
		}
	}
	operation := name == "execute_code_operation"
	durable := direct || operation || control
	var waitMS int64
	if operation {
		if invalid := r.h.index[name].prepare(args); invalid != nil {
			return invalid
		}
		n, ok := integer(args["wait_timeout_ms"])
		if !ok || n < 0 || n > 30000 {
			return failure("invalid_wait_timeout")
		}
		waitMS = int64(n)
		code := strings.TrimSpace(args["code"].(string))
		if code == "" {
			return failure("invalid_params")
		}
		args = object{"request_id": args["request_id"], "code": code, "execution_context": args["execution_context"]}
		name = "execute_code"
	}
	key := uuid.NewString()
	_, explicitKey := args["request_id"]
	if explicitKey && slices.Contains(dvcExtendedReads, name) {
		// These form commands have no public request_id parameter.
		return failure("invalid_params")
	}
	if v, ok := args["request_id"]; ok {
		key, _ = v.(string)
		delete(args, "request_id")
		if n := utf8.RuneCountInString(key); n == 0 || n > 128 {
			return failure("invalid_request_id")
		}
	}
	// The first journal lookup consumes both the queue budget and the start
	// budget. Only an explicit key gets a separate lookup while the route is
	// occupied. That slot never promotes itself to a dispatch.
	var original *dvcSession
	start := time.Now()
	startDeadline := start.Add(startBudget)
	mayDispatch := r.occupied.CompareAndSwap(false, true)
	if mayDispatch {
		defer r.occupied.Store(false)
		r.mu.Lock()
		original = r.active
		r.mu.Unlock()
	} else {
		if !explicitKey || !r.retryLookup.CompareAndSwap(false, true) {
			return failure("channel_busy")
		}
		defer r.retryLookup.Store(false)
	}
	lookupCtx, stop := context.WithDeadline(ctx, start.Add(admissionWait))
	defer stop()
	var prior, fp string
	err := r.h.j.db.QueryRowContext(lookupCtx, "SELECT id,fingerprint FROM operations JOIN dvc_delivery ON operation=id WHERE channel=? AND binding=? AND request_key=?", r.name, r.binding, key).Scan(&prior, &fp)
	if err != nil && err != sql.ErrNoRows {
		if lookupCtx.Err() != nil {
			return failure(admissionFailure(ctx, "channel_busy"))
		}
		return failure("operation_store_unavailable")
	}
	if !durable && !dvcReadTool(name) {
		return failure("tool_unavailable")
	}
	if !durable {
		if invalid := r.h.index[name].prepare(args); invalid != nil {
			return invalid
		}
	}
	if name == "execute_query" {
		q, _ := args["query"].(string)
		if strings.TrimSpace(q) == "" {
			return failure("invalid_params")
		}
		if args["params"] == nil {
			args["params"] = object{}
		}
	}
	canonical, err := json.Marshal(object{"tool": name, "params": args})
	if err != nil {
		return failure("invalid_params")
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(canonical))
	if prior != "" {
		if fp != fingerprint {
			return failure("request_conflict")
		}
		traceFrom(ctx).event(callEvent{Stage: "reused"})
		v := r.snapshotContext(lookupCtx, prior)
		if operation {
			return v
		}
		if result, ok := v["result"].(object); ok {
			return result
		}
		if v["success"] == true {
			v["success"] = false
			if v["error"] == nil {
				v["error"] = "operation_pending"
			}
		}
		return v
	}
	if operation {
		if out := r.localRetry(lookupCtx, key, args, false); out != nil {
			if out["success"] == true {
				traceFrom(ctx).event(callEvent{Stage: "reused"})
			}
			return out
		}
	}
	if !mayDispatch || lookupCtx.Err() != nil {
		return failure(admissionFailure(ctx, "channel_busy"))
	}
	// Existing receipts and idempotent replays above need no dispatch.
	// A new job must reach only the generation that registered the handler.
	if generation != original.generation() {
		return failure("consumer_changed")
	}
	r.mu.Lock()
	s := r.active
	ready := r.ready
	reason := r.reason
	r.mu.Unlock()
	if s == nil || s != original || s.lease != nil && !s.lease.current() {
		return failure("consumer_unavailable")
	}
	if !ready && reason != "channel_busy" {
		return failure("consumer_unavailable")
	}
	if !slices.Contains(s.tools, name) {
		return failure("tool_unavailable")
	}
	ctx, cancel := context.WithDeadline(ctx, startDeadline)
	defer cancel()
	id := uuid.NewString()
	c := &dvcCall{key: dvcKey{id, uuid.NewString(), s.gen, fingerprint}, ctx: ctx, request: key, tool: name, done: make(chan object, 1)}
	c.internalRead = !explicitKey && !durable
	if durable {
		c.reserved = make(chan string, 1)
	}
	j := job{id: id, tool: name, args: args, journal: r.h.j}
	c.deadline = startDeadline
	// Encode the invariant part once. Append the remaining start budget at
	// dispatch, after the channel wait and durable reservation.
	c.command, err = json.Marshal(struct {
		Generation string `json:"generation"`
		dvcKey
		Job object `json:"job"`
	}{s.gen, c.key, j.wire()})
	if err != nil || len(c.command)+len(`,"start_ms":180000`) > s.w.lim.Request {
		return failure("message_too_large")
	}
	select {
	case <-ctx.Done():
		return failure("timeout")
	case <-s.stopped:
		return failure("consumer_unavailable")
	case <-lookupCtx.Done():
		return failure(admissionFailure(ctx, "channel_busy"))
	case s.submit <- c:
	}
	if durable {
		// Once the session accepts the submission it always reports the
		// reservation before doing I/O. Disconnecting the SDK only ends its wait.
		if reason := <-c.reserved; reason != "" {
			return dvcRefusal(reason)
		}
	}
	if operation {
		if waitMS > 0 {
			timer := time.NewTimer(time.Duration(waitMS) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
			case <-s.stopped:
			case <-c.done:
			}
		}
		return r.snapshot(id)
	}
	syncReply := func(reply object) object {
		if direct {
			formatExecutionTime(reply)
		}
		if direct || control {
			// The ordinary result stays flat. Expose the two identifiers
			// from the durable reservation, never from the executor.
			reply["operation_id"], reply["request_id"] = id, key
			if reply["result_available"] == false {
				reply["status"] = reply["execution_outcome"]
				reply["delivery_status"], reply["result_unavailable_reason"] = "summary_only", reply["error"]
			}
		}
		return reply
	}
	select {
	case reply := <-c.done:
		return syncReply(reply)
	case <-s.stopped:
		select {
		case reply := <-c.done:
			return syncReply(reply)
		default:
		}
	case <-ctx.Done():
	}
	state := r.snapshot(id)
	if v, ok := state["result"].(object); ok {
		return syncReply(v)
	}
	code := "consumer_unavailable"
	if ctx.Err() != nil {
		code = "timeout"
	}
	if direct || control {
		// Losing the wait cannot cancel an issued job. Expose only the
		// receipt fields needed to look it up, never resubmit it here.
		out := object{"success": false, "error": code, "operation_id": id, "request_id": key,
			"status": "unknown", "lifecycle_outcome": "unknown"}
		for _, field := range []string{"status", "execution_outcome", "delivery_status", "result_available", "result_unavailable_reason", "ack_pending"} {
			if v, ok := state[field]; ok {
				out[field] = v
			}
		}
		return out
	}
	if c.internalRead && !r.protectRead(c) {
		// The generated key is not usable until the promotion has committed.
		return failure("operation_store_unavailable")
	}
	return object{"success": false, "error": code, "operation_id": id, "request_id": key, "status": state["status"]}
}
