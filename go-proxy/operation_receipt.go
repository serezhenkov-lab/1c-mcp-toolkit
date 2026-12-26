package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
)

const resultLimit = 4 << 20

// Only the executor can confirm a denial. A transport error says nothing
// about the effects of the application code.
func executionOutcome(out object) string {
	if out["lifecycle_outcome"] == "unknown" {
		return "unknown"
	}
	if out["success"] == true {
		return "succeeded"
	}
	if out["success"] == false && out["lifecycle_outcome"] == "rejected" {
		switch out["rejection_reason"] {
		case "mode_deny", "user_declined", "approval_stale":
			return "rejected"
		}
	}
	return "failed"
}

func shortResult(id, state, reason, rejection string) object {
	out := object{"operation_id": id, "success": false, "error": reason, "execution_outcome": state, "result_available": false}
	if state == "rejected" {
		out["rejection_reason"] = rejection
	}
	if state == "unknown" {
		out["lifecycle_outcome"] = "unknown"
	}
	return out
}

func receiptFields(v object, state, rejection string, ackPending bool) {
	if state == "" {
		state = "unknown"
	}
	delivery := "pending"
	if v["result"] != nil {
		delivery = "stored"
	}
	switch v["error"] {
	case "reconciled_unknown":
		delivery = "reconciled"
		v["reconciled"] = true
		// A legacy error body can remain pinned for duplicate verification.
		// It is not an application's result after manual reconciliation.
		v["result"], v["result_expires_at"] = nil, nil
	case "not_dispatched", "start_deadline_exceeded":
		delivery, state = "not_dispatched", "not_dispatched"
	case "result_expired":
		delivery = "expired"
	case "result_storage_quota", "message_too_large", "result_serialization_failed":
		delivery = "summary_only"
		v["result"] = shortResult(v["operation_id"].(string), state, v["error"].(string), rejection)
	}
	v["execution_outcome"], v["delivery_status"], v["result_available"] = state, delivery, delivery == "stored"
	v["result_unavailable_reason"] = nil
	if delivery != "stored" {
		v["result_unavailable_reason"] = v["error"]
	}
	if ackPending {
		v["ack_pending"] = true
	}
}

// A summary for an HTTP/file result is represented by fixed journal fields.
// A failed commit must never replace the pending response in memory.
func commitReceipt(tx *sql.Tx, out, summary object) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	if summary != nil {
		clear(out)
		maps.Copy(out, summary)
	}
	return nil
}

func finishOperation(tx *sql.Tx, id string, out object) (object, error) {
	delete(out, "execution_outcome")
	delete(out, "result_available")
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	raw := bytes.TrimSuffix(b.Bytes(), []byte{'\n'})
	return storeReceipt(tx, id, out, executionOutcome(out), "", raw, false)
}

// DVC must retain the exact verified body (including the wire id), even if
// local JSON encoding would expand XML or Unicode. Never ACK a local fallback.
func storeReceipt(tx *sql.Tx, id string, out object, state, reason string, raw []byte, dvc bool) (object, error) {
	var used int64
	if err := tx.QueryRow("SELECT (SELECT coalesce(sum(result_bytes+progress_bytes),0) FROM operations WHERE "+livePayload+" AND id<>?) + (SELECT coalesce(sum(reserve_bytes),0) FROM operations WHERE reserve_bytes>0 AND id<>?)", id, id).Scan(&used); err != nil {
		return nil, err
	}
	var summary object
	var rejection string
	if state == "rejected" {
		rejection, _ = out["rejection_reason"].(string)
	}
	if len(raw) > resultLimit || used+int64(len(raw)) > payloadLimit {
		if dvc {
			return nil, errors.New("DVC result storage unavailable")
		}
		reason = "result_storage_quota"
		summary = shortResult(id, state, reason, rejection)
		raw = nil
	}
	err := requireTransition(tx.Exec(`UPDATE operations SET state=?,execution_outcome=?,rejection_reason=nullif(?,''),
 result=nullif(?,''),result_bytes=?,updated=unixepoch('subsec'),
 expires=CASE WHEN ? THEN unixepoch('subsec')+86400 END,error_code=nullif(?,''),
 progress=NULL,progress_bytes=0,reserve_bytes=0,ack_pending=?
 WHERE id=? AND state IN ('running','awaiting_approval')`,
		state, state, rejection, string(raw), len(raw), len(raw) > 0, reason, dvc, id))
	return summary, err
}
