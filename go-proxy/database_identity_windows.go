package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Keep the original registration envelope: old receivers reject a non-digest
// rather than silently accepting the logical ID without checking its location.
type databaseIdentity struct{ id, source, location string }

type databaseHome struct {
	source, location string
	generation       int64
}

// Only the operator can declare a second path to the same storage. A copy
// must never grant itself an alias. A move invalidates earlier aliases.
type locationAlias struct {
	Primary    string `json:"primary"`
	Alternate  string `json:"alternate"`
	Generation int64  `json:"generation"`
}

// The registry serializes registrations. Moves happen before the registry
// becomes visible, so a cached home is immutable for the running process.
type databaseHomes struct {
	current    sync.Map
	candidates sync.Map
}

func (r *channelRegistry) admitDatabase(id databaseIdentity, existing bool) string {
	if id.source == "" && r.cfg.RequireIdentity {
		return "channel_obsolete"
	}
	v, ok := r.homes.current.Load(id.id)
	if !ok {
		if why := id.admit(r.j.db, existing); why != "" {
			return why
		}
		if id.source == "" {
			return ""
		}
		var home databaseHome
		if err := r.j.db.QueryRow("SELECT source,location_id,generation FROM database_home WHERE database_id=?", id.id).Scan(&home.source, &home.location, &home.generation); err != nil {
			return "registration_unavailable"
		}
		v = home
		r.homes.current.Store(id.id, home)
	}
	home := v.(databaseHome)
	if home.source != id.source || home.location != id.location {
		if id.source == home.source {
			if a, ok := r.cfg.DatabaseAliases[id.id]; ok && a.Generation == home.generation && a.Primary == home.location && a.Alternate == id.location {
				return ""
			}
			r.homes.candidates.Store(id.id, id.location)
		}
		return "database_location_conflict"
	}
	return ""
}

func (r *channelRegistry) loadHomes() error {
	rows, err := r.j.db.Query("SELECT database_id,source,location_id,generation FROM database_home")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var home databaseHome
		if err := rows.Scan(&id, &home.source, &home.location, &home.generation); err != nil {
			return err
		}
		if !databaseID.MatchString(id) || !databaseID.MatchString(home.location) || home.generation < 1 || (home.source != "own" && home.source != "bsp") {
			return errors.New("invalid database_home")
		}
		r.homes.current.Store(id, home)
	}
	return rows.Err()
}

func parseIdentity(wire string) (databaseIdentity, bool) {
	if databaseID.MatchString(wire) {
		return databaseIdentity{id: wire}, true
	}
	if len(wire) != 136 {
		return databaseIdentity{}, false
	}
	p := strings.Split(wire, ":")
	if len(p) != 4 || p[0] != "v2" || (p[1] != "bsp" && p[1] != "own") || !databaseID.MatchString(p[2]) || !databaseID.MatchString(p[3]) || p[2] == p[3] {
		return databaseIdentity{}, false
	}
	return databaseIdentity{p[2], p[1], p[3]}, true
}

const databaseSchema = `CREATE TABLE IF NOT EXISTS database_home(
 database_id TEXT PRIMARY KEY, source TEXT NOT NULL CHECK(source IN ('bsp','own')),
 location_id TEXT NOT NULL, generation INTEGER NOT NULL CHECK(generation>0))`

type databaseMove struct {
	ID         string    `json:"database_id"`
	From       string    `json:"from"`
	To         string    `json:"to"`
	Generation int64     `json:"generation"`
	Expires    time.Time `json:"expires"`
}

// A GUID is shared by a restored DT. Only the proxy's independent journal
// decides which location owns its existing names. Never learn a second
// location from a hello, a timer, a disconnect or an empty lease table.
func (id databaseIdentity) admit(db *sql.DB, existing bool) string {
	var source, location string
	err := db.QueryRow("SELECT source,location_id FROM database_home WHERE database_id=?", id.id).Scan(&source, &location)
	if err == sql.ErrNoRows {
		if id.source == "" {
			return ""
		}
		if existing {
			return "channel_obsolete"
		}
		_, err = db.Exec("INSERT INTO database_home VALUES(?,?,?,1)", id.id, id.source, id.location)
		if err == nil {
			return ""
		}
	}
	if err != nil {
		return "registration_unavailable"
	}
	if source != id.source || location != id.location {
		return "database_location_conflict"
	}
	return ""
}

// Executed before recovery, directory scanning or any listener starts.
// The exclusive journal locks exclude concurrent owners, including a proxy
// with a different TCP port. All channels follow a single atomic row update.
func (r *channelRegistry) moveDatabase(m databaseMove, now time.Time) error {
	if !databaseID.MatchString(m.ID) || !databaseID.MatchString(m.From) || !databaseID.MatchString(m.To) || m.From == m.To || m.Generation < 1 {
		return errors.New("invalid database_move")
	}
	db := r.j.db
	var generation int64
	var location string
	if err := db.QueryRow("SELECT location_id,generation FROM database_home WHERE database_id=?", m.ID).Scan(&location, &generation); err != nil {
		return fmt.Errorf("database_move: %w", err)
	}
	if generation == m.Generation+1 && location == m.To {
		return nil
	}
	if generation != m.Generation || location != m.From || !now.Before(m.Expires) {
		return errors.New("expired or stale database_move")
	}
	var unresolved bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM channel_binding b WHERE b.database_id=? AND
 (EXISTS(SELECT 1 FROM file_dispatch f WHERE f.channel=b.name AND f.cleaned=0)
 OR EXISTS(SELECT 1 FROM operations o WHERE o.channel=b.name AND o.state IN ('queued','running','awaiting_approval','unknown'))))`, m.ID).Scan(&unresolved); err != nil || unresolved {
		return errors.New("database_move: reconciliation required")
	}
	for _, b := range r.bindings {
		if b.database == m.ID && r.disabled(b.name) {
			return errors.New("database_move: reconciliation required")
		}
	}
	dir := filepath.Join(filepath.Dir(r.cfg.journal), "rdp")
	path := filepath.Join(dir, "operations.sqlite3")
	if _, err := os.Stat(path); err == nil {
		lock, err := lockDir(dir)
		if err != nil {
			return err
		}
		defer lock.Close()
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		u := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(abs), RawQuery: "mode=ro"}
		d, err := sql.Open("sqlite", u.String())
		if err != nil {
			return err
		}
		defer d.Close()
		var pending bool
		err = d.QueryRow(`SELECT EXISTS(SELECT 1 FROM dvc_binding b WHERE b.db=? AND
  (EXISTS(SELECT 1 FROM dvc_delivery d WHERE d.binding=b.binding AND d.digest IS NULL)
  OR EXISTS(SELECT 1 FROM operations o WHERE o.channel=b.name AND (o.state IN ('queued','running','awaiting_approval')
   OR (o.state='unknown' AND o.error_code IS NOT 'reconciled_unknown')))))`, m.ID).Scan(&pending)
		if err != nil || pending {
			return errors.New("database_move: verify DVC recovery")
		}
	} else if !os.IsNotExist(err) {
		return err
	} else {
		for _, e := range r.endpoints {
			if e.db == m.ID {
				return errors.New("database_move: missing DVC journal")
			}
		}
	}
	if err := requireTransition(db.Exec("UPDATE database_home SET location_id=?,generation=generation+1 WHERE database_id=? AND generation=? AND location_id=?", m.To, m.ID, m.Generation, m.From)); err != nil {
		return err
	}
	r.homes.current.Delete(m.ID)
	r.homes.candidates.Delete(m.ID)
	return nil
}
