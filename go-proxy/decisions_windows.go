package main

import (
	"log"
	"time"
)

// Decision evidence contains only protocol identifiers and fixed reason codes.
// A review is independent of the business result, including after a restart.
const decisionSchema = `
CREATE INDEX IF NOT EXISTS file_unresolved ON file_dispatch(channel,state,session);
CREATE TABLE IF NOT EXISTS file_review (
 channel TEXT NOT NULL, session TEXT NOT NULL, id TEXT NOT NULL, generation INTEGER NOT NULL,
 revision INTEGER NOT NULL, actor_sid TEXT NOT NULL, check_number INTEGER NOT NULL,
 reviewed_at INTEGER NOT NULL, PRIMARY KEY(channel,id)
);
CREATE TABLE IF NOT EXISTS file_decision(
 seq INTEGER PRIMARY KEY, stamp INTEGER NOT NULL, channel TEXT NOT NULL,
 session TEXT NOT NULL,id TEXT NOT NULL,event TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS file_issue_revision AFTER INSERT ON file_dispatch BEGIN
 UPDATE file_channel SET revision=revision+1 WHERE channel=NEW.channel;
END;
CREATE TRIGGER IF NOT EXISTS file_outcome_revision AFTER UPDATE OF state,reason ON file_dispatch BEGIN
 UPDATE file_channel SET revision=revision+1 WHERE channel=NEW.channel;
 INSERT INTO file_decision(stamp,channel,session,id,event)
 SELECT unixepoch(),NEW.channel,NEW.session,NEW.id,
 CASE WHEN OLD.state='unknown' AND NEW.state='finished' THEN 'late_receipt' ELSE NEW.reason END
 WHERE NEW.reason<>'' OR OLD.state='unknown';
END;
CREATE TRIGGER IF NOT EXISTS file_decision_limit AFTER INSERT ON file_decision BEGIN
 DELETE FROM file_decision WHERE seq<=NEW.seq-10000;
END;
`

// Called with the disk owner held. Publish a complete, immutable snapshot
// only after the filesystem work has finished. Keep old evidence on DB error.
func (l *lane) updateDiagnostics(j *journal, err error) error {
	return l.publishFileDiagnostics(j, err, nil)
}

func (l *lane) publishFileDiagnostics(j *journal, err error, snapshot *fileCycleSnapshot) error {
	var gen, rev int64
	var records []evidence
	e := j.db.QueryRow("SELECT generation,revision FROM file_channel WHERE channel=?", l.name).Scan(&gen, &rev)
	if e == nil && l.files != nil {
		if err == nil && snapshot != nil {
			records = snapshot.records
		} else {
			records, e = l.outstanding()
		}
	}
	if e != nil && err == nil {
		err = e
	}
	l.mutex.Lock()
	if e == nil {
		l.diag.records = records
		l.diag.generation, l.diag.revision = gen, rev
		l.diag.reviewed = nil
		for _, d := range records {
			if d.reviewed && d.key != "" {
				if l.diag.reviewed == nil {
					l.diag.reviewed = map[string]bool{}
				}
				l.diag.reviewed[d.key] = true
			}
		}
	}
	l.diag.reason = fileReason(err)
	l.diag.ioSince = time.Time{}
	if err != nil {
		l.gateLocked(true, "")
	}
	mode, why := l.admissionLocked()
	change := mode + "/" + why
	previous := l.diag.previous
	l.diag.previous = change
	l.mutex.Unlock()
	if change != previous {
		id := ""
		for _, d := range records {
			if d.state == "unknown" && !d.reviewed {
				id = d.id
				break
			}
		}
		log.Printf("file_decision channel=%s generation=%d event=admission mode=%s reason=%s command_id=%s", l.name, gen, mode, why, id)
	}
	return err
}
