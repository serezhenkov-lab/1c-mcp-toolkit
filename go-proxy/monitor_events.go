package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Only allow-listed metadata crosses the asynchronous boundary. Never enqueue
// SDK requests, result maps, caller-supplied keys, error strings or closures.
type callEvent struct {
	operationView
	catalog                                 *catalogObservation
	sourceConnection                        string
	taskHash                                string
	sourceKey                               string
	ID, Channel, Tool, Transport            string
	Job, Session, Operation, OperationState string
	Stage, Outcome, Reason, Receipt         string
	FormJournal                             string
	At                                      time.Time
	Duration, Limit, Rows, Execution        *int64
}
type callTrace struct {
	sourceKey   string
	id, channel string
	h           *callHistory
	details     bool
	limit       *int64
}
type traceKey struct{}

func traceFrom(ctx context.Context) *callTrace { t, _ := ctx.Value(traceKey{}).(*callTrace); return t }
func (t *callTrace) event(e callEvent) bool {
	if t == nil {
		return false
	}
	e.ID, e.Channel = t.id, t.channel
	e.sourceKey = t.sourceKey
	return t.h.enqueue(e)
}
func (l *lane) fileEvent(d evidence, e callEvent) {
	if l.monitor == nil || e.Stage == "" {
		return
	}
	if _, ok := l.monitor.visible()[l.name]; !ok {
		return
	}
	e.Channel, e.Job, e.Session = l.name, d.id, d.sid
	if d.tracked && e.Receipt != "" {
		// A restart may have lost the MCP return with the operation ID.
		// The file receipt still describes the operation, not that return.
		e.Operation = d.id
	}
	e.sourceKey = l.name
	l.monitor.history.enqueue(e)
}
func lifecycleEvent(body object) callEvent {
	switch body["lifecycle_event"] {
	case "awaiting_approval":
		return callEvent{Stage: "approval"}
	case "running":
		return callEvent{Stage: "running"}
	}
	return callEvent{}
}
func classify(out object) (string, string) {
	if out["lifecycle_outcome"] == "unknown" {
		return "unknown", "execution_unknown"
	}
	if out["success"] != false {
		return "success", ""
	}
	switch out["rejection_reason"] {
	case "mode_deny", "user_declined", "approval_stale":
		return "denied", out["rejection_reason"].(string)
	}
	code, _ := out["error"].(string)
	if strings.HasPrefix(code, "invalid_params") {
		return "error", "invalid_params"
	}
	switch code {
	case "operation_quota_exceeded":
		switch reason, _ := out["reason"].(string); reason {
		case "active_limit", "payload_limit", "key_limit", "page_reserve", "sqlite_full", "completion_reserve", "channel_read_limit":
			return "error", reason
		}
		return "error", code
	case "channel_queue_full", "start_deadline_exceeded", "result_storage_quota", "result_serialization_failed", "result_expired":
		return "error", code
	case "delivery_unknown", "connection_lost", "reconciled_unknown":
		return "unknown", code
	case "mode_deny", "user_declined", "approval_stale":
		return "denied", code
	case "cancelled", "canceled", "cancelled_before_dispatch":
		return "cancelled", "cancelled"
	case "expired_before_claim":
		if out["started"] == false {
			return "cancelled", "expired_before_claim"
		}
		return "error", code
	case "channel_busy", "message_too_large", "operation_pending", "storage_unavailable", "timeout":
		return "error", code
	case "file_channel_blocked", "file_channel_read_only", "file_repeat_blocked", "consumer_changed", "consumer_unavailable", "request_conflict", "operation_not_found", "operation_store_unavailable", "tool_unavailable", "client_context_unavailable", "invalid_request_id", "invalid_wait_timeout":
		return "error", code
	case "Для разрешения на весь сеанс выберите режим в форме обработки 1С.":
		return "denied", "mode_deny"
	}
	return "error", "tool_error"
}
func receiptEvent(body object) callEvent {
	state, reason := classify(body)
	e := callEvent{Stage: "received", Receipt: state, Reason: reason}
	if n, ok := integer(body["execution_ms"]); ok && n >= 0 && n <= 86400000 {
		e.Execution = &n
	}
	return e
}

// Only a validated journal commit may produce a summary. Responses to
// untracked calls can contain arbitrary user fields with the same names.
func committedReceipt(body object, tracked bool) callEvent {
	e := receiptEvent(body)
	if !tracked {
		return e
	}
	if reason, _ := body["error"].(string); body["success"] == false && body["result_available"] == false && (reason == "result_storage_quota" || reason == "message_too_large" || reason == "result_serialization_failed") {
		v := projectOperation(body)
		if v.ExecutionOutcome != "" {
			e.operationView = operationView{ExecutionOutcome: v.ExecutionOutcome, ResultAvailable: new(bool), DeliveryStatus: "summary_only", ResultReason: reason}
		}
		return e
	}
	// A confirmed receipt describes the committed body at receipt time.
	// An exact expiry and current availability come from a journal snapshot.
	e.DeliveryStatus = "stored"
	e.ExecutionOutcome = executionOutcome(body)
	return e
}
func (m *proxyMonitor) observe(ctx context.Context, channel string, route *dvcRoute, req *mcp.CallToolRequest, known bool, next mcp.MethodHandler) (result mcp.Result, err error) {
	c, ok := m.observationSource(channel)
	if !ok || c.dvc != route {
		return next(ctx, "tools/call", req)
	}
	start := time.Now()
	name := req.Params.Name
	if !known {
		name = "unknown_tool"
	}
	transport := "Streamable HTTP"
	if req.Session.ID() == "" {
		transport = "SSE"
	}
	t := &callTrace{id: uuid.NewString(), channel: channel, h: m.history, details: c.Details, sourceKey: c.storageKey(channel)}
	var task string
	if known && m.usePassword && m.password != nil {
		raw, _ := req.Params.Meta[taskMetaKey].(string)
		task = taskDigest(raw)
	}
	t.event(callEvent{Stage: "started", Tool: name, Transport: transport, At: start, sourceConnection: c.Connection, taskHash: task})
	defer func() {
		ms := time.Since(start).Milliseconds()
		e := callEvent{Stage: "returned", Duration: &ms, Outcome: "error", Reason: "tool_error", Limit: t.limit}
		if r, ok := result.(*mcp.CallToolResult); ok && r != nil && !r.IsError && err == nil {
			wrapper, _ := r.StructuredContent.(object)
			out, _ := wrapper["result"].(object)
			if _, wrapped := wrapper["result"]; !wrapped {
				out = wrapper
			}
			e.Outcome, e.Reason = classify(out)
			if (name == "execute_code" && route != nil && out["status"] != nil) || name == "execute_code_operation" || name == "get_operation" || name == "get_operation_by_request_id" {
				if id, _ := out["operation_id"].(string); canonical(id) {
					e.Operation = id
					e.operationView = projectOperation(out)
					switch out["status"] {
					case "queued", "running", "awaiting_approval", "succeeded", "failed", "unknown", "rejected", "result_expired":
						e.OperationState = out["status"].(string)
					}
				}
			}
			if name == "execute_query" && t.details {
				if data, ok := out["data"].([]any); ok {
					n := int64(len(data))
					e.Rows = &n
				}
			}
		} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			e.Stage = "stopped"
			e.Outcome, e.Reason = "cancelled", "cancelled"
			if errors.Is(err, context.DeadlineExceeded) {
				e.Outcome, e.Reason = "error", "timeout"
			}
		} else if name == "unknown_tool" {
			e.Reason = "unknown_tool"
		}
		t.event(e)
	}()
	return next(context.WithValue(ctx, traceKey{}, t), "tools/call", req)
}

// Only the finite vocabulary of the operation contract is persisted.
// Metadata on the MCP lookup must never turn a lookup success into proof
// of command execution, or a missing result into permission to retry.
type operationView struct {
	AckPending       bool    `json:",omitempty"`
	ExecutionOutcome string  `json:",omitempty"`
	DeliveryStatus   string  `json:",omitempty"`
	ResultAvailable  *bool   `json:",omitempty"`
	ResultReason     string  `json:",omitempty"`
	ResultExpiresAt  float64 `json:",omitempty"`
}

func projectOperation(out object) operationView {
	v := operationView{AckPending: out["ack_pending"] == true}
	switch state, _ := out["execution_outcome"].(string); state {
	case "succeeded", "failed", "rejected", "unknown", "not_dispatched":
		v.ExecutionOutcome = state
	}
	switch stage, _ := out["delivery_status"].(string); stage {
	case "stored", "summary_only", "expired", "pending", "not_dispatched", "reconciled":
		v.DeliveryStatus = stage
	}
	if available, ok := out["result_available"].(bool); ok {
		v.ResultAvailable = &available
	}
	switch reason, _ := out["result_unavailable_reason"].(string); reason {
	case "message_too_large", "result_storage_quota", "result_serialization_failed", "result_expired",
		"start_deadline_exceeded", "not_dispatched", "reconciled_unknown", "reconciling",
		"executor_restarted", "delivery_unknown", "consumer_changed":
		v.ResultReason = reason
	}
	if at, ok := out["result_expires_at"].(float64); ok && at > 0 {
		v.ResultExpiresAt = at
	}
	return v
}

func (v *operationView) expire(now time.Time) {
	if v.ResultExpiresAt > 0 && v.DeliveryStatus == "stored" && float64(now.UnixMilli())/1000 >= v.ResultExpiresAt {
		v.DeliveryStatus, v.ResultReason = "expired", "result_expired"
		v.ResultAvailable = new(bool)
	}
}

type callRecord struct {
	operationView
	ID, Channel, Tool, Transport            string
	Info                                    channelInfo
	Start                                   time.Time
	Job, Session, Operation, OperationState string
	Outcome, MCP, Reason, Receipt           string
	FormJournal                             string `json:",omitempty"`
	Duration, Limit, Rows, Execution        *int64
	Times                                   map[string]time.Time
	Order                                   []string
}

func (r *callRecord) apply(e callEvent) {
	if e.FormJournal != "" {
		r.FormJournal = e.FormJournal
	}
	if e.Tool != "" {
		r.Tool = e.Tool
	}
	if e.Job != "" {
		r.Job = e.Job
	}
	if e.Session != "" {
		r.Session = e.Session
	}
	if e.Operation != "" {
		r.Operation, r.OperationState = e.Operation, e.OperationState
	}
	if e.DeliveryStatus != "" && (r.DeliveryStatus == "" || r.DeliveryStatus == "pending" || e.DeliveryStatus != "pending" && e.ResultAvailable != nil) {
		r.operationView = e.operationView
	}
	if e.Stage != "" {
		r.Times[e.Stage] = e.At
		r.Order = append(r.Order, e.Stage)
	}
	if e.Outcome != "" {
		r.Outcome, r.MCP = e.Outcome, e.Outcome
		// A successful MCP snapshot may describe a denied operation.
		if e.Reason != "" || r.Receipt == "" {
			r.Reason = e.Reason
		}
		r.Duration, r.Limit, r.Rows = e.Duration, e.Limit, e.Rows
		if e.Stage == "stopped" && !r.Times["dispatched"].IsZero() {
			r.Outcome = "unknown"
		}
		if e.Reason == "delivery_unknown" {
			r.Times["stopped"] = e.At
			r.Order = append(r.Order, "stopped")
		}
	}
	if e.Receipt != "" {
		r.Receipt, r.Execution = e.Receipt, e.Execution
		if e.Stage == "conflict" {
			r.Reason = "conflict"
		}
		if e.Reason != "" {
			r.Reason = e.Reason
		}
	}
	// A short MCP wait can finish before the executor requests approval.
	// Keep the MCP result and advance only the linked operation.
	switch r.OperationState {
	case "queued", "running", "awaiting_approval":
		if !r.Times["running"].IsZero() {
			r.OperationState = "running"
		} else if !r.Times["approval"].IsZero() {
			r.OperationState = "awaiting_approval"
		}
	}
	// A disconnect during a receipt replay is not a new execution.
	// Preserve the committed outcome when only its confirmation is missing.
	if e.Stage == "delivery_unknown" && r.Operation != "" && r.Receipt == "" {
		r.OperationState = "unknown"
		r.operationView = operationView{ExecutionOutcome: "unknown", DeliveryStatus: "pending", ResultAvailable: new(bool), ResultReason: e.ResultReason}
	}
	if e.Stage == "withdrawn" && r.Operation != "" {
		r.OperationState = "failed"
	}
	if r.Receipt != "" && r.Operation == "" && (r.Outcome == "unknown" || r.Outcome != "active" && !r.Times["conflict"].IsZero()) {
		r.Outcome = r.Receipt
	}
	if r.Operation != "" && r.Receipt != "" {
		r.OperationState = map[string]string{"success": "succeeded", "error": "failed", "denied": "rejected", "unknown": "unknown", "cancelled": "cancelled"}[r.Receipt]
		if r.ExecutionOutcome != "" && r.DeliveryStatus == "summary_only" {
			r.OperationState = r.ExecutionOutcome
		}
	}
}
