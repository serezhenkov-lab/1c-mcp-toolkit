package main

import (
	"context"
	"database/sql"
	"log"
	"time"
)

const (
	activeLimit         = 10000
	keyLimit            = 100000
	payloadLimit        = 64 << 20
	pageReserve         = 8 << 20
	readLimitPerChannel = 2500
	readBytesPerChannel = payloadLimit / 4
	batchRows           = 64
	batchBytes          = 4 << 20

	activeStates   = "state IN ('queued','running','awaiting_approval')"
	terminalStates = "state IN ('succeeded','failed','rejected')"
	expiredResult  = terminalStates + " AND expires IS NOT NULL AND expires<=unixepoch('subsec')"
	hasPayload     = "(result_bytes>0 OR progress_bytes>0)"
	livePayload    = hasPayload + " AND NOT (" + expiredResult + ")"
)

// Older rows may only have a terminal state. A delivery error alone cannot
// establish execution. Use the same interpretation before and after cleanup.
const receiptOutcome = `coalesce(execution_outcome, CASE
 WHEN error_code IN ('result_storage_quota','message_too_large','result_serialization_failed') THEN 'unknown'
 WHEN ` + terminalStates + ` THEN state END)`

// Keep the existing unique (channel, request_key) constraint as the permanent
// identity store. No second source of truth or copy of the business result.
const retentionSchema = `
 CREATE TABLE IF NOT EXISTS operation_maintenance (
 id INTEGER PRIMARY KEY CHECK(id=1), completed INTEGER NOT NULL);
 CREATE INDEX IF NOT EXISTS file_retention ON file_dispatch(updated) WHERE cleaned=1;
 CREATE INDEX IF NOT EXISTS operation_active ON operations(state) WHERE ` + activeStates + `;
 CREATE INDEX IF NOT EXISTS operation_reserve ON operations(reserve_bytes) WHERE reserve_bytes>0;
 CREATE INDEX IF NOT EXISTS operation_reads ON operations(channel,state,expires) WHERE internal_read=1;
 CREATE INDEX IF NOT EXISTS operation_expiry ON operations(expires) WHERE ` + terminalStates + `;
 CREATE INDEX IF NOT EXISTS operation_payload ON operations(state,expires,result_bytes,progress_bytes)
 WHERE ` + hasPayload + `;
`

type usage struct {
	reserved                                            int64
	keys, active, payload, pageSize, pages, free, limit int64
}

func measure(tx *sql.Tx) (usage, error) {
	var u usage
	err := tx.QueryRow(`SELECT (SELECT count(*) FROM operations),
 (SELECT count(*) FROM operations WHERE `+activeStates+`),
 (SELECT coalesce(sum(reserve_bytes),0) FROM operations WHERE reserve_bytes>0),
 (SELECT coalesce(sum(result_bytes+progress_bytes),0) FROM operations WHERE `+livePayload+`),
 (SELECT page_size FROM pragma_page_size),(SELECT page_count FROM pragma_page_count),
 (SELECT freelist_count FROM pragma_freelist_count)`).Scan(&u.keys, &u.active, &u.reserved, &u.payload, &u.pageSize, &u.pages, &u.free)
	if err == nil {
		err = tx.QueryRow("PRAGMA max_page_count").Scan(&u.limit)
	}
	return u, err
}

func (u usage) reason() string {
	return u.admissionReason(resultLimit)
}

func (u usage) admissionReason(required int64) string {
	switch {
	case u.keys >= keyLimit:
		return "key_limit"
	case u.active >= activeLimit:
		return "active_limit"
	case u.payload >= payloadLimit:
		return "payload_limit"
	case (u.limit-u.pages+u.free)*u.pageSize <= pageReserve+u.reserved+required:
		return "page_reserve"
	case u.payload+u.reserved+required > payloadLimit:
		return "completion_reserve"
	}
	return ""
}

type quotaError struct{ reason string }

func (*quotaError) Error() string { return "operation_quota_exceeded" }

func (j *journal) report() object {
	if cached := j.stats.Load(); cached != nil {
		if time.Now().Unix()-(*cached)["sampled_at"].(int64) >= 60 {
			signalMaintenance(j.sample)
		}
		return *cached
	}
	return object{"state": "initializing"}
}

func (j *journal) refresh() error {
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	u, err := measure(tx)
	if err != nil {
		return err
	}
	var expired, unknown, stored, pending, last int64
	err = tx.QueryRow(`SELECT
 (SELECT coalesce(max(completed),0) FROM operation_maintenance),
 (SELECT count(*) FROM operations WHERE state='result_expired'),
 (SELECT count(*) FROM operations WHERE state='unknown'),
 (SELECT coalesce(sum(result_bytes+progress_bytes),0) FROM operations WHERE `+hasPayload+`),
 (SELECT count(*) FROM file_dispatch WHERE cleaned=0 OR (receipt GLOB 'v1:*' AND ack_reaped=0))`).Scan(&last, &expired, &unknown, &stored, &pending)
	if err != nil {
		return err
	}
	state := "ok"
	if u.reason() != "" {
		state = "full"
	} else if u.keys*5 >= keyLimit*4 || u.active*5 >= activeLimit*4 || (u.payload+u.reserved)*5 >= payloadLimit*4 || (u.pages-u.free)*5 >= u.limit*4 {
		state = "warning"
	}
	data := object{"state": state, "reason": u.reason(), "sampled_at": time.Now().Unix(),
		"reserved_bytes": u.reserved, "reserved_limit_bytes": payloadLimit,
		"cleanup_interval_seconds": j.interval.Seconds(), "last_cleanup": last, "keys": u.keys, "key_limit": keyLimit, "active": u.active, "active_limit": activeLimit,
		"expired": expired, "unknown": unknown, "pending_delivery": pending,
		"payload_bytes": u.payload, "payload_limit_bytes": payloadLimit, "stored_payload_bytes": stored,
		"file_bytes": u.pages * u.pageSize, "page_size": u.pageSize, "free_pages": u.free, "max_pages": u.limit,
		"used_bytes": (u.pages - u.free) * u.pageSize, "reserve_bytes": pageReserve}
	if j.dvc {
		data["read_limit_per_channel"] = readLimitPerChannel
		data["read_bytes_per_channel"] = readBytesPerChannel
	}
	j.stats.Store(&data)
	return nil
}

// Sampling /health must never wait behind the SQLite writer.
func signalMaintenance(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (j *journal) maintenanceError() {
	log.Print("journal maintenance failed")
	data := object{"state": "unavailable", "reason": "maintenance_failed", "sampled_at": time.Now().Unix()}
	j.stats.Store(&data)
}

// Persist only completed passes. An interrupted pass resumes on the next
// start because the previous deadline remains due. Pressure never retries a job.
func (j *journal) maintain(ctx context.Context) {
	delay := time.Duration(0)
	if err := j.refresh(); err != nil {
		j.maintenanceError()
	} else {
		sample := *j.stats.Load()
		last := time.Unix(sample["last_cleanup"].(int64), 0)
		if sample["reason"] != "page_reserve" && !last.After(time.Now()) {
			delay = time.Until(last.Add(j.interval))
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	var lastAttempt time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-j.sample:
			if err := j.refresh(); err != nil {
				j.maintenanceError()
			}
			continue
		case <-j.pressure:
			if time.Since(lastAttempt) < time.Minute {
				continue
			}
		case <-timer.C:
		}
		lastAttempt = time.Now()
		more, err := j.sweep()
		if err == nil && more {
			timer.Reset(100 * time.Millisecond)
			continue
		}
		if err == nil {
			_, err = j.db.Exec("INSERT OR REPLACE INTO operation_maintenance(id,completed) VALUES(1,unixepoch())")
		}
		if err != nil {
			j.maintenanceError()
			timer.Reset(time.Minute)
			continue
		}
		if err = j.refresh(); err != nil {
			j.maintenanceError()
		}
		timer.Reset(j.interval)
	}
}

// The terminal predicate is evaluated in the same statement as the write.
// At most 64 rows, and stop after crossing 4 MiB (one last result may overlap).
const expireBatch = `WITH candidates AS MATERIALIZED (
 SELECT rowid AS rid,result_bytes+progress_bytes AS bytes FROM operations
 WHERE ` + expiredResult + `
 AND NOT EXISTS(SELECT 1 FROM file_dispatch d WHERE d.channel=operations.channel AND d.id=operations.id
 AND (d.cleaned=0 OR d.state NOT IN ('finished','cancelled')))
 ORDER BY expires,rowid LIMIT ?
), bounded AS (
 SELECT rid,coalesce(sum(bytes) OVER (ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING),0) AS prior FROM candidates
)
UPDATE operations SET execution_outcome=` + receiptOutcome + `,state='result_expired',error_code='result_expired',
 result=NULL,result_bytes=0,progress=NULL,progress_bytes=0
 WHERE rowid IN (SELECT rid FROM bounded WHERE prior<?) AND ` + expiredResult

// cleaned alone means the proxy removed the execution files. A v1 form
// can still be waiting for ack.json at that point. Keep its receipt.
const removable = `cleaned=1 AND state IN ('finished','cancelled')
 AND (receipt NOT GLOB 'v1:*' OR ack_reaped=1)
 AND (operation_id IS NULL OR EXISTS (SELECT 1 FROM operations o WHERE o.id=file_dispatch.operation_id
 AND o.channel=file_dispatch.channel AND o.state IN ('succeeded','failed','rejected','result_expired')))`

func (j *journal) sweep() (bool, error) {
	result, err := j.db.Exec(expireBatch, batchRows, batchBytes)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	result, err = j.db.Exec(`DELETE FROM file_dispatch WHERE rowid IN
 (SELECT rowid FROM file_dispatch WHERE updated<=unixepoch()-86400 AND `+removable+`
 ORDER BY updated LIMIT ?)`, batchRows)
	if err != nil {
		return false, err
	}
	m, err := result.RowsAffected()
	if err == nil && j.dvc {
		count, e := j.sweepDVCReads()
		if e != nil {
			return false, e
		}
		if count == batchRows {
			return true, nil
		}
	}
	return n > 0 || m == batchRows, err
}
