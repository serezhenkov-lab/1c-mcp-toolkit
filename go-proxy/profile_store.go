package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// The operations journal holds the exclusive directory lock for the proxy lifetime.
// Use a separate file, connection and quota so profile pressure never evicts operations.
type profileStore struct {
	db        *sql.DB
	now       func() time.Time
	transfers sync.Map // exact channel name -> *profileTransfer
	closing   atomic.Bool
}

const profileRetention = 7 * 24 * time.Hour
const profileBytes = 96 << 20

type profileMeta struct {
	DeliveryError string     `json:"delivery_error,omitempty"`
	ID            string     `json:"measurement_id"`
	Base          string     `json:"base_id"`
	Scenario      string     `json:"scenario"`
	Started       time.Time  `json:"started_at"`
	Deadline      time.Time  `json:"deadline"`
	Finished      *time.Time `json:"finished_at,omitempty"`
	Reason        string     `json:"reason"`
	Collection    string     `json:"collection"`
	Partial       bool       `json:"partial"`
	Pinned        bool       `json:"pinned"`
	Lines         int        `json:"lines"`
}
type storedProfile struct {
	Targets []measuredTarget `json:"targets"`
	Rows    []*measureRow    `json:"rows"`
	Warning string           `json:"warning,omitempty"`
}

func openProfiles(dir string, now func() time.Time) (*profileStore, error) {
	db, err := sql.Open("sqlite", filepath.Join(dir, "measurements.sqlite3"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	p := &profileStore{db: db, now: now}
	_, err = db.Exec(`PRAGMA synchronous=FULL; PRAGMA journal_mode=DELETE; PRAGMA max_page_count=131072;
 CREATE TABLE IF NOT EXISTS measurements(
 channel TEXT NOT NULL,id TEXT NOT NULL,started INTEGER NOT NULL,finished INTEGER,
 pinned INTEGER NOT NULL DEFAULT 0,meta TEXT NOT NULL,payload BLOB NOT NULL, PRIMARY KEY(channel,id));
 CREATE INDEX IF NOT EXISTS profiles_by_channel ON measurements(channel,started DESC);
 CREATE INDEX IF NOT EXISTS profiles_expiry ON measurements(pinned,finished);
 UPDATE measurements SET finished=?,meta=json_set(meta,'$.reason','interrupted','$.partial',json('true'),'$.collection','interrupted','$.finished_at',?) WHERE finished IS NULL;`, now().UnixMilli(), now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		db.Close()
		return nil, err
	}
	return p, nil
}
func (p *profileStore) cutoff() int64 { return p.now().Add(-profileRetention).UnixMilli() }
func (p *profileStore) prune() error {
	_, err := p.db.Exec("DELETE FROM measurements WHERE rowid IN (SELECT rowid FROM measurements WHERE pinned=0 AND finished<=? LIMIT 32)", p.cutoff())
	return err
}
func (p *profileStore) maintain(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	defer p.closeTransfers()
	for {
		if err := p.prune(); err != nil {
			log.Printf("profile cleanup: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
func (p *profileStore) save(channel string, m *measurement) error {
	if p == nil {
		return errors.New("profile journal unavailable")
	}
	meta := m.meta
	meta.Lines = len(m.rows)
	meta.Partial = m.partial()
	m.meta = meta
	info, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	snap := storedProfile{Targets: m.targets, Warning: m.problem, Rows: make([]*measureRow, 0, len(m.rows))}
	for _, r := range m.rows {
		snap.Rows = append(snap.Rows, r)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	if len(raw) > profileBytes {
		return errors.New("profile snapshot exceeds 96 MiB")
	}
	var buf bytes.Buffer
	z, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if _, err = z.Write(raw); err != nil {
		return err
	}
	if err = z.Close(); err != nil {
		return err
	}
	var finish any
	if meta.Finished != nil {
		finish = meta.Finished.UnixMilli()
	}
	_, err = p.db.Exec(`INSERT INTO measurements(channel,id,started,finished,meta,payload) VALUES(?,?,?,?,?,?)
 ON CONFLICT(channel,id) DO UPDATE SET finished=excluded.finished, meta=excluded.meta,payload=excluded.payload`, channel, m.id, meta.Started.UnixMilli(), finish, string(info), buf.Bytes())
	return err
}
func (m *measurement) partial() bool {
	return m.active || !m.allReceived() || m.problem != "" || !m.settled
}

const visibleProfile = "finished IS NOT NULL AND (pinned=1 OR finished>?)"

func (p *profileStore) load(channel, id string) (*measurement, error) {
	var meta string
	var data []byte
	var pin bool
	err := p.db.QueryRow("SELECT meta,payload,pinned FROM measurements WHERE channel=? AND id=? AND "+visibleProfile, channel, id, p.cutoff()).Scan(&meta, &data, &pin)
	if err != nil {
		return nil, fmt.Errorf("profile unavailable: %w", err)
	}
	var m measurement
	if err = json.Unmarshal([]byte(meta), &m.meta); err != nil {
		return nil, err
	}
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer z.Close()
	raw, err := io.ReadAll(io.LimitReader(z, profileBytes+1))
	if err != nil {
		return nil, err
	}
	var snap storedProfile
	if err = json.Unmarshal(raw, &snap); err != nil {
		return nil, err
	}
	m.id = id
	m.meta.Pinned = pin
	m.targets = snap.Targets
	m.problem = snap.Warning
	m.settled = !m.meta.Partial
	m.rows = make(map[measureKey]*measureRow, len(snap.Rows))
	for _, r := range snap.Rows {
		m.rows[r.measureKey] = r
	}
	return &m, nil
}
func (p *profileStore) list(channel string, offset, limit int) (object, error) {
	if limit == 0 {
		limit = 25
	}
	if limit < 1 || limit > 100 || offset < 0 {
		return nil, errors.New("invalid history page")
	}
	rows, err := p.db.Query("SELECT meta,pinned FROM measurements WHERE channel=? AND "+visibleProfile+" ORDER BY started DESC,id LIMIT ? OFFSET ?", channel, p.cutoff(), limit+1, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []profileMeta{}
	for rows.Next() {
		var info string
		var pin bool
		if err = rows.Scan(&info, &pin); err != nil {
			return nil, err
		}
		var meta profileMeta
		if err = json.Unmarshal([]byte(info), &meta); err != nil {
			return nil, err
		}
		meta.Pinned = pin
		items = append(items, meta)
	}
	return object{"items": items[:min(limit, len(items))], "has_more": len(items) > limit}, rows.Err()
}
func (p *profileStore) change(channel, id string, pinned *bool) error {
	where := " WHERE channel=? AND id=? AND " + visibleProfile
	query := "DELETE FROM measurements"
	args := []any{channel, id, p.cutoff()}
	if pinned != nil {
		query = "UPDATE measurements SET pinned=?"
		args = append([]any{*pinned}, args...)
	}
	res, err := p.db.Exec(query+where, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("profile unavailable")
	}
	return nil
}
