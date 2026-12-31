package main

import (
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The RDP journal keeps the old generation for audit and revocation. The
// matching revision in the main journal catches separately restored backups.
const rebindSchema = `;
CREATE TABLE IF NOT EXISTS dvc_rebind(
 revision TEXT PRIMARY KEY, name TEXT NOT NULL, changed INTEGER NOT NULL,
 store_id TEXT NOT NULL, profile TEXT NOT NULL, old_db TEXT NOT NULL,
 old_binding TEXT NOT NULL, old_principal TEXT NOT NULL, db TEXT NOT NULL,
 binding TEXT NOT NULL UNIQUE);
CREATE INDEX IF NOT EXISTS rebind_name ON dvc_rebind(name,changed);`

const localRebindSchema = `;
CREATE TABLE IF NOT EXISTS channel_revision(
 name TEXT PRIMARY KEY COLLATE NOCASE, revision TEXT NOT NULL, binding TEXT NOT NULL);`

var errRebind = errors.New("channel rebind: verify both journals before admitting commands")

// Called before installing routes. SQLite recovers partial transactions on
// open. Do not repair a mismatched backup by inventing a new endpoint.
func (h *dvcHub) loadRebindings() error {
	h.retiredBindings = make(map[string]bool)
	h.rebound = make(map[string]bool)
	h.previous = make(map[string][]string)
	local := map[string][2]string{}
	if reg := h.registry; reg != nil {
		rows, err := reg.j.db.Query("SELECT name,revision,binding FROM channel_revision")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name, revision, binding string
			if rows.Scan(&name, &revision, &binding) != nil {
				return errRebind
			}
			local[name] = [2]string{revision, binding}
		}
		if rows.Err() != nil {
			return errRebind
		}
	}
	rows, err := h.j.db.Query(`SELECT a.name,a.revision,a.old_db,a.old_binding,a.old_principal,a.binding,a.store_id,a.profile,
	COALESCE(b.binding=a.binding AND b.db=a.db AND b.name=a.name COLLATE BINARY,0)
	FROM dvc_rebind a LEFT JOIN dvc_binding b ON b.name=a.name ORDER BY a.rowid`)
	if err != nil {
		return err
	}
	defer rows.Close()
	latest := map[string]bool{}
	for rows.Next() {
		var name, rev, db, old, principal, binding, store, profile string
		var current bool
		if rows.Scan(&name, &rev, &db, &old, &principal, &binding, &store, &profile, &current) != nil || !dvcUUID(rev) || !dvcUUID(binding) || profile != h.proxy {
			return errRebind
		}
		latest[name] = current
		if old != "" {
			h.retiredBindings[old] = true
			h.previous[binding] = append(h.previous[old], dvcHistoryKey(profile, old, principal, db, name))
		}
		if !current {
			continue
		}
		h.rebound[binding] = true
		if store != "" && (h.registry == nil || store != h.registry.storeID || local[name] != [2]string{rev, binding}) {
			latest[name] = false
		}
		delete(local, name)
	}
	if rows.Err() != nil {
		return errRebind
	}
	for name := range local {
		latest[name] = false
	}
	for name, ok := range latest {
		if !ok {
			if h.registry == nil {
				return errRebind
			}
			h.registry.deactivate(name)
		}
	}
	return nil
}

// Use a dedicated connection. ATTACH with DELETE journals and FULL sync
// gives both on-disk databases the same commit point, even on process exit.
// No attachment survives the action or changes a pooled reader's settings.
func (h *dvcHub) storeRebind(m dvcHello, gen string, v rebindVersion) error {
	db, err := sql.Open("sqlite", filepath.Join(h.root, "operations.sqlite3"))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA busy_timeout=500; PRAGMA synchronous=FULL"); err != nil {
		return err
	}
	schema, store := "main.", ""
	if reg := h.registry; reg != nil {
		var file string
		if err = reg.j.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&file); err != nil || file == "" {
			return errRebind
		}
		path := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(file), RawQuery: "mode=rw"}
		if _, err = db.Exec("ATTACH DATABASE ? AS local", path.String()); err != nil {
			return err
		}
		if _, err = db.Exec("PRAGMA local.synchronous=FULL"); err != nil {
			return err
		}
		store, schema = reg.storeID, "local."
	}
	for _, prefix := range []string{"main.", schema} {
		var mode string
		var sync int
		if db.QueryRow("PRAGMA "+prefix+"journal_mode").Scan(&mode) != nil || mode != "delete" ||
			db.QueryRow("PRAGMA "+prefix+"synchronous").Scan(&sync) != nil || sync != 2 {
			return errRebind
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	f, name, rev := v.denial, m.Channel, uuid.NewString()
	old, principal := "", ""
	if v.route != nil {
		old, principal = v.route.binding, v.route.principal
	}
	if err = requireTransition(tx.Exec(`INSERT INTO dvc_rebind(revision,name,changed,store_id,profile,old_db,old_binding,old_principal,db,binding)
		SELECT ?,?,?,?,?,?,?,?,?,? WHERE EXISTS(SELECT 1 FROM dvc_profile WHERE id=?)
		AND NOT EXISTS(SELECT 1 FROM dvc_rebind WHERE old_binding=? OR binding=?)`,
		rev, name, time.Now().UnixNano(), store, h.proxy, f.oldDB, old, principal, m.DB, m.Binding, h.proxy, m.Binding, m.Binding)); err != nil {
		return err
	}
	if old != "" {
		if err = requireTransition(tx.Exec("DELETE FROM dvc_binding WHERE name=? COLLATE BINARY AND db=? AND binding=? AND principal=? AND bound=1", name, f.oldDB, old, principal)); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM dvc_link WHERE binding=?", old); err != nil {
			return err
		}
	}
	if _, err = tx.Exec("INSERT INTO dvc_binding(name,binding,principal,db,generation) VALUES(?,?,?,?,?)", name, m.Binding, m.Principal, m.DB, gen); err != nil {
		return err
	}
	if reg := h.registry; reg != nil {
		if _, err = tx.Exec("INSERT INTO dvc_link(binding,version,store_id,profile,name,principal,db) VALUES(?,1,?,?,?,?,?)", m.Binding, store, h.proxy, name, m.Principal, m.DB); err != nil {
			return err
		}
		if err = requireTransition(tx.Exec(`INSERT OR REPLACE INTO local.channel_revision(name,revision,binding)
			SELECT ?,?,? WHERE EXISTS(SELECT 1 FROM local.channel_store WHERE singleton=1 AND id=?)`, name, rev, m.Binding, store)); err != nil {
			return err
		}
		if old != "" {
			if err = requireTransition(tx.Exec("DELETE FROM local.channel_endpoint WHERE name=? COLLATE BINARY AND database_id=? AND profile=? AND binding=? AND principal=?", name, f.oldDB, h.proxy, old, principal)); err != nil {
				return err
			}
		}
		if _, err = tx.Exec("INSERT INTO local.channel_endpoint(name,database_id,profile,binding,principal) VALUES(?,?,?,?,?)", name, m.DB, h.proxy, m.Binding, m.Principal); err != nil {
			return err
		}
		if b := reg.bindings[strings.ToLower(name)]; b.database != "" {
			if err = requireTransition(tx.Exec("UPDATE local.channel_binding SET database_id=? WHERE name=? COLLATE BINARY AND database_id=?", m.DB, name, f.oldDB)); err != nil {
				return err
			}
		}
		// Retire the file session under the same commit. The file worker's
		// normal startSession creates a fresh directory before reopening.
		for _, q := range []string{
			"INSERT OR IGNORE INTO local.retired_session SELECT DISTINCT channel,session FROM local.file_dispatch WHERE channel=? AND cleaned=1",
			"INSERT OR IGNORE INTO local.retired_session SELECT channel,session FROM local.file_channel WHERE channel=?",
			"DELETE FROM local.file_channel WHERE channel=?",
		} {
			if _, err = tx.Exec(q, name); err != nil {
				return err
			}
		}
		// A local operation is indexed by name alone. Preserve its receipt
		// outside the namespace accessible to the newly authorized client.
		if _, err = tx.Exec("UPDATE local.operations SET channel=? WHERE channel=?", "retired:"+rev+":"+name, name); err != nil {
			return err
		}
	}
	if f.id.source != "" {
		if _, err = tx.Exec("INSERT OR IGNORE INTO "+schema+"database_home(database_id,source,location_id,generation) VALUES(?,?,?,1)", m.DB, f.id.source, f.id.location); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	var ok int
	if db.QueryRow("SELECT 1 FROM dvc_binding JOIN dvc_rebind USING(name,binding,db) WHERE revision=? AND binding=? AND db=? AND generation=?", rev, m.Binding, m.DB, gen).Scan(&ok) != nil {
		return errRebind
	}
	if store != "" && db.QueryRow("SELECT 1 FROM local.channel_revision JOIN local.channel_endpoint USING(name,binding) WHERE revision=? AND binding=? AND database_id=? AND profile=? AND principal=?", rev, m.Binding, m.DB, h.proxy, m.Principal).Scan(&ok) != nil {
		return errRebind
	}
	return nil
}
