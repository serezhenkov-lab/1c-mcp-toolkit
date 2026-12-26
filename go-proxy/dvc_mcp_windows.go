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

func (r *dvcRoute) mcpHandler() http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "toolkit-proxy", Version: proxyVersion}, nil)
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if call, ok := req.(*mcp.CallToolRequest); ok && method == "tools/call" && call.Params != nil && r.h.monitor != nil {
				return r.h.monitor.observe(ctx, r.name, r, call, r.h.index, next)
			}
			return next(ctx, method, req)
		}
	})
	for _, name := range []string{"execute_query", "get_metadata", "execute_code_operation", "get_operation", "get_operation_by_request_id", "get_channel_status"} {
		def := r.h.index[name]
		schema := object{"type": "object", "properties": object{}, "additionalProperties": false}
		description := "Read the DVC channel status"
		if name == "get_channel_status" {
			description = "Статус канала DVC из памяти GoProxy. Связь с транспортом, контакт формы, допуск, база и доступные сведения о версиях. Данные о компьютере зависят от разрешений монитора."
		}
		if def != nil {
			if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
				panic(err)
			}
			description = def.Description
		}
		if name == "execute_query" || name == "get_metadata" || name == "get_operation_by_request_id" {
			schema["properties"].(object)["request_id"] = object{"type": "string", "minLength": 1, "maxLength": 128}
			if name == "get_operation_by_request_id" {
				schema["required"] = []string{"request_id"}
				description = "Read an existing operation by its original request_id without dispatching a command"
			}
		}
		server.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := object{}
			if raw := req.Params.Arguments; len(raw) != 0 && (!dvcJSON(raw) || dvcDecode(raw, &args) != nil) {
				return asMCP(name, failure("invalid_params"))
			}
			return asMCP(name, r.invoke(ctx, name, args))
		})
	}
	return channelMCPHandler(func(*http.Request) *mcp.Server { return server })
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
	// Only the journalled API may issue code. Waiting is a property of the
	// caller, not part of the command fingerprint or its start deadline.
	operation := name == "execute_code_operation"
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
	if v, ok := args["request_id"]; ok {
		key, _ = v.(string)
		delete(args, "request_id")
		if n := utf8.RuneCountInString(key); n == 0 || n > 128 {
			return failure("invalid_request_id")
		}
	} else if name == "get_operation_by_request_id" {
		return failure("invalid_request_id")
	}
	// The first journal lookup consumes both the queue budget and the start
	// budget. Only an explicit key gets a separate lookup while the route is
	// occupied. That slot never promotes itself to a dispatch.
	lookupCtx := ctx
	var original *dvcSession
	var startDeadline time.Time
	var mayDispatch bool
	if name != "get_operation_by_request_id" {
		start := time.Now()
		startDeadline = start.Add(startBudget)
		mayDispatch = r.occupied.CompareAndSwap(false, true)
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
		var stop context.CancelFunc
		lookupCtx, stop = context.WithDeadline(ctx, start.Add(admissionWait))
		defer stop()
	}
	var prior, fp string
	err := r.h.j.db.QueryRowContext(lookupCtx, "SELECT id,fingerprint FROM operations JOIN dvc_delivery ON operation=id WHERE channel=? AND binding=? AND request_key=?", r.name, r.binding, key).Scan(&prior, &fp)
	if err != nil && err != sql.ErrNoRows {
		if lookupCtx.Err() != nil {
			return failure(admissionFailure(ctx, "channel_busy"))
		}
		return failure("operation_store_unavailable")
	}
	if name == "get_operation_by_request_id" {
		if len(args) != 0 {
			return failure("invalid_params")
		}
		if prior == "" {
			if out := r.localRetry(lookupCtx, key, nil, true); out != nil {
				return out
			}
		}
		return r.snapshotContext(lookupCtx, prior)
	}
	if !operation && name != "execute_query" && name != "get_metadata" {
		return failure("tool_unavailable")
	}
	if !operation {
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
	c.internalRead = !explicitKey && !operation
	if operation {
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
	if operation {
		// Once the session accepts the submission it always reports the
		// reservation before doing I/O. Disconnecting the SDK only ends its wait.
		if reason := <-c.reserved; reason != "" {
			return dvcRefusal(reason)
		}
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
	select {
	case reply := <-c.done:
		return reply
	case <-s.stopped:
		select {
		case reply := <-c.done:
			return reply
		default:
		}
	case <-ctx.Done():
	}
	state := r.snapshot(id)
	if v, ok := state["result"].(object); ok {
		return v
	}
	code := "consumer_unavailable"
	if ctx.Err() != nil {
		code = "timeout"
	}
	if c.internalRead && !r.protectRead(c) {
		// The generated key is not usable until the promotion has committed.
		return failure("operation_store_unavailable")
	}
	return object{"success": false, "error": code, "operation_id": id, "request_id": key, "status": state["status"]}
}
