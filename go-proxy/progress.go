package main

import (
	"database/sql"
	"encoding/json"
)

func integer(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

func progressPayload(value any) (string, bool) {
	p, ok := value.(map[string]any)
	if !ok || len(p) != 4 {
		return "", false
	}
	switch p["phase"] {
	case "executing", "waiting", "observing":
	default:
		return "", false
	}
	count, ok := integer(p["completed_count"])
	if !ok || count < 0 || count > 1000000 {
		return "", false
	}
	elapsed, ok := integer(p["elapsed_ms"])
	if !ok || elapsed < 0 || elapsed > 86400000 {
		return "", false
	}
	step, exists := p["last_confirmed_step"]
	if !exists || (count == 0) != (step == nil) {
		return "", false
	}
	switch step {
	case nil, "activate", "open_choice_list", "select_choice", "toggle_check", "clear", "input_text", "finish_edit", "action", "add", "open":
	default:
		return "", false
	}
	raw, err := json.Marshal(p)
	return string(raw), err == nil && len(raw) <= 1024
}

func (j *journal) observe(id string, body object) bool {
	event, _ := body["lifecycle_event"].(string)
	seq, ok := integer(body["lifecycle_seq"])
	if !ok {
		return false
	}
	var payload string
	if event == "progress" {
		if seq < 3 || seq > 100000 {
			return false
		}
		if payload, ok = progressPayload(body["progress"]); !ok {
			return false
		}
	} else if body["progress"] != nil || !(event == "awaiting_approval" && seq == 1 || event == "running" && seq == 2) {
		return false
	}

	tx, err := j.db.Begin()
	if err != nil {
		return false
	}
	defer tx.Rollback()
	var state string
	var previousSeq int64
	var previousPayload sql.NullString
	err = tx.QueryRow("SELECT state,event_seq,progress FROM operations WHERE id=?", id).Scan(&state, &previousSeq, &previousPayload)
	if err != nil || (state != "running" && state != "awaiting_approval") || seq < previousSeq {
		return false
	}
	// The file bridge sees the same lifecycle file on every poll until it is replaced.
	if seq == previousSeq {
		if event == "progress" {
			return previousPayload.Valid && previousPayload.String == payload
		}
		return state == event
	}

	var res sql.Result
	if event == "progress" {
		res, err = tx.Exec(`UPDATE operations SET state='running',event_seq=?,progress=?,progress_bytes=?,
            reserve_bytes=CASE WHEN reserve_bytes>0 THEN reserve_bytes+progress_bytes-? ELSE 0 END,updated=unixepoch('subsec')
            WHERE id=? AND (progress IS NULL OR (json_extract(progress,'$.completed_count')<=json_extract(?,'$.completed_count')
            AND json_extract(progress,'$.elapsed_ms')<=json_extract(?,'$.elapsed_ms')))
            AND (reserve_bytes>0 OR (SELECT COALESCE(SUM(result_bytes+progress_bytes),0) FROM operations WHERE `+livePayload+`)-progress_bytes+?
              +(SELECT coalesce(sum(reserve_bytes),0) FROM operations WHERE reserve_bytes>0)<=?)`,
			seq, payload, len(payload), len(payload), id, payload, payload, len(payload), payloadLimit)
	} else {
		res, err = tx.Exec("UPDATE operations SET state=?,event_seq=?,updated=unixepoch('subsec') WHERE id=?", event, seq, id)
	}
	return requireTransition(res, err) == nil && tx.Commit() == nil
}
