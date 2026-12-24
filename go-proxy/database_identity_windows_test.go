package main

import (
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDatabaseHome(t *testing.T) {
	root := t.TempDir()
	db, from, to := strings.Repeat("1", 64), strings.Repeat("a", 64), strings.Repeat("b", 64)
	wire := "v2:own:" + db + ":"
	bind := func(r *channelRegistry, name, id, want string) {
		t.Helper()
		instance, attempt := uuid.NewString(), uuid.NewString()
		b, why := r.bind(name, id, instance, attempt, false, time.Now())
		if why != want {
			t.Fatalf("%s: got %q expected %q", name, why, want)
		}
		if why == "" && (b.database != db || r.leave(name, instance, attempt, r.receipt(name, instance, attempt), false) != "released") {
			t.Fatal("bad owner or lease")
		}
	}
	t.Run("first admission", func(t *testing.T) {
		r := testRegistry(t, root, nil)
		bind(r, "one", wire+from, "")
		bind(r, "two", wire+from, "")
		bind(r, "one", wire+to, "database_location_conflict")
		bind(r, "one", db, "database_location_conflict")
		bind(r, "one", "v2:bsp:"+db+":"+from, "database_location_conflict")
		bind(r, "one", "v2:own:"+to+":"+from, "channel_conflict")
		bind(r, "one", wire+from+":extra", "invalid_registration")
	})
	t.Run("copy cannot win after restart", func(t *testing.T) {
		r := testRegistry(t, root, nil)
		r.cfg.journal = filepath.Join(root, "operations.sqlite3")
		bind(r, "one", wire+to, "database_location_conflict")
		move := databaseMove{db, from, to, 1, time.Now().Add(time.Minute)}
		alternate := strings.Repeat("7", 64)
		r.cfg.DatabaseAliases = map[string]locationAlias{db: {from, alternate, 1}}
		bind(r, "one", wire+alternate, "")
		if _, err := r.j.db.Exec("INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated) VALUES ('test','two','key','fp','execute_code','unknown',1,1)"); err != nil {
			t.Fatal(err)
		}
		if err := r.moveDatabase(move, time.Now()); err == nil {
			t.Fatal("unresolved sibling allowed move")
		}
		if _, err := r.j.db.Exec("UPDATE operations SET state='done' WHERE id='test'"); err != nil {
			t.Fatal(err)
		}
		if err := r.moveDatabase(move, time.Now().Add(time.Hour)); err == nil {
			t.Fatal("expired move")
		}
		if err := r.moveDatabase(move, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := r.moveDatabase(move, time.Now()); err != nil {
			t.Fatal(err)
		}
		bind(r, "one", wire+from, "database_location_conflict")
		bind(r, "one", wire+alternate, "database_location_conflict")
		bind(r, "two", wire+to, "")
		move.From, move.To = to, from
		if err := r.moveDatabase(move, time.Now()); err == nil {
			t.Fatal("reused generation")
		}
	})
	t.Run("revocation persists", func(t *testing.T) {
		r := testRegistry(t, root, nil)
		bind(r, "one", wire+from, "database_location_conflict")
		bind(r, "one", wire+to, "")
	})
}

func TestDatabaseIdentityConcurrentClone(t *testing.T) {
	for _, source := range []string{"own", "bsp"} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			prefix := "v2:" + source + ":" + strings.Repeat("1", 64) + ":"
			original, clone := prefix+strings.Repeat("a", 64), prefix+strings.Repeat("b", 64)
			t.Run("establish", func(t *testing.T) {
				r := testRegistry(t, root, nil)
				instance, attempt := uuid.NewString(), uuid.NewString()
				_, why := r.bind("alpha", original, instance, attempt, false, time.Now())
				if why != "" || r.leave("alpha", instance, attempt, r.receipt("alpha", instance, attempt), false) != "released" {
					t.Fatal("failed to prepare offline owner", why)
				}
			})
			r := testRegistry(t, root, nil)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for _, tc := range []struct{ name, wire, want string }{
				{"alpha", original, ""},
				{"alpha", clone, "database_location_conflict"},
				{"beta", original, ""},
				{"other", clone, "database_location_conflict"},
			} {
				wg.Add(1)
				go func(name, wire, want string) {
					defer wg.Done()
					<-start
					_, why := r.bind(name, wire, uuid.NewString(), uuid.NewString(), false, time.Now())
					if why != want {
						t.Errorf("%s: got %q, want %q", name, why, want)
					}
				}(tc.name, tc.wire, tc.want)
			}
			close(start)
			wg.Wait()
			var count int
			if err := r.j.db.QueryRow("SELECT count(*) FROM channel_binding WHERE name IN ('alpha','beta','other')").Scan(&count); err != nil || count != 2 {
				t.Fatalf("expected only original bindings, count=%d err=%v", count, err)
			}
		})
	}
}

func TestDatabaseIdentityStrictUpgrade(t *testing.T) {
	root := t.TempDir()
	id, location := strings.Repeat("a", 64), strings.Repeat("b", 64)
	t.Run("legacy", func(t *testing.T) {
		r := testRegistry(t, root, nil)
		if _, why := r.bind("old", location, uuid.NewString(), uuid.NewString(), false, time.Now()); why != "" {
			t.Fatal(why)
		}
		if _, why := r.bind("new", "v2:own:"+id+":"+location, uuid.NewString(), uuid.NewString(), false, time.Now()); why != "" {
			t.Fatal(why)
		}
	})
	for i := 0; i < 2; i++ {
		t.Run("restart", func(t *testing.T) {
			cfg := settings{AutoRegister: true, RequireIdentity: true, exchange: filepath.Join(root, "exchange")}
			j, err := openJournal(filepath.Join(root, "operations.sqlite3"))
			if err != nil {
				t.Fatal(err)
			}
			defer j.close()
			reg, err := openRegistry(t.Context(), cfg, j, nil, &sync.Mutex{}, map[string]*lane{}, map[string]*mcp.Server{})
			if err != nil {
				t.Fatal(err)
			}
			defer reg.close()
			if !reg.disabled("old") || reg.disabled("new") {
				t.Fatal("wrong legacy state")
			}
			if _, why := reg.bind("old", "v2:own:"+id+":"+location, uuid.NewString(), uuid.NewString(), false, time.Now()); why != "channel_obsolete" {
				t.Fatal(why)
			}
			if _, why := reg.bind("new", "v2:own:"+id+":"+location, uuid.NewString(), uuid.NewString(), false, time.Now()); why != "" {
				t.Fatal(why)
			}
		})
	}
}

func TestDatabaseHomeDVC(t *testing.T) {
	r, h := openUnifiedStand(t, t.TempDir())
	m := testHello()
	id := m.DB
	m.DB = "v2:bsp:" + id + ":" + strings.Repeat("c", 64)
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
	if _, why := r.bind(m.Channel, "v2:bsp:"+id+":"+strings.Repeat("b", 64), uuid.NewString(), uuid.NewString(), true, time.Now()); why != "database_location_conflict" {
		t.Fatal(why)
	}
	*m.Resume = true
	m.Attempt = uuid.NewString()
	m.DB = id
	w = localDVC(t, h)
	sendDVC(t, w, dHello, m)
	receiveDVC(t, w, dError)
}
