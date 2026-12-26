package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// Single-connection cache. Only the physical byte count is incremental.
// A read must still subtract logically expired bytes even before sweeping.
const payloadCounter = `
 CREATE TEMP TABLE quota_bytes (n INTEGER, inverse INTEGER, epoch INTEGER);
 INSERT INTO quota_bytes SELECT total, -total, (SELECT data_version FROM pragma_data_version)
 FROM (SELECT coalesce(sum(result_bytes+progress_bytes),0) AS total FROM operations WHERE ` + hasPayload + `);
 CREATE TEMP TRIGGER q_insert AFTER INSERT ON main.operations BEGIN
 UPDATE quota_bytes SET n=n+new.result_bytes+new.progress_bytes,inverse=inverse-new.result_bytes-new.progress_bytes; END;
 CREATE TEMP TRIGGER q_delete AFTER DELETE ON main.operations BEGIN
 UPDATE quota_bytes SET n=n-old.result_bytes-old.progress_bytes,inverse=inverse+old.result_bytes+old.progress_bytes; END;
 CREATE TEMP TRIGGER q_change AFTER UPDATE OF result_bytes,progress_bytes ON main.operations BEGIN
 UPDATE quota_bytes SET n=n+new.result_bytes+new.progress_bytes-old.result_bytes-old.progress_bytes,
 inverse=inverse-new.result_bytes-new.progress_bytes+old.result_bytes+old.progress_bytes; END;`

const countedBytes = `(SELECT n-(SELECT coalesce(sum(result_bytes+progress_bytes),0) FROM operations INDEXED BY operation_expiry WHERE ` + expiredResult + `)
 FROM temp.quota_bytes WHERE n>=0 AND n=-inverse AND epoch=(SELECT data_version FROM pragma_data_version)
 AND (SELECT count(*) FROM sqlite_temp_master WHERE type='trigger' AND name IN ('q_insert','q_change','q_delete'))=3)`

func pilotUsage(tx *sql.Tx) (usage, error) {
	var u usage
	err := tx.QueryRow(`SELECT (SELECT count(*) FROM operations),
 (SELECT count(*) FROM operations WHERE `+activeStates+`),
 (SELECT coalesce(sum(reserve_bytes),0) FROM operations WHERE reserve_bytes>0),`+countedBytes+`,
 (SELECT page_size FROM pragma_page_size),(SELECT page_count FROM pragma_page_count),
 (SELECT freelist_count FROM pragma_freelist_count)`).Scan(&u.keys, &u.active, &u.reserved, &u.payload, &u.pageSize, &u.pages, &u.free)
	if err != nil || u.payload < 0 {
		return measure(tx)
	}
	return u, tx.QueryRow("PRAGMA max_page_count").Scan(&u.limit)
}

func pilotComplete(tx *sql.Tx, id string, fast bool) error {
	var used int64
	query := "SELECT (SELECT coalesce(sum(result_bytes+progress_bytes),0) FROM operations WHERE " + livePayload + " AND id<>?1) + (SELECT coalesce(sum(reserve_bytes),0) FROM operations WHERE reserve_bytes>0 AND id<>?1)"
	if fast {
		query = "SELECT " + countedBytes + "-(SELECT result_bytes+progress_bytes FROM operations WHERE id=?1)+(SELECT coalesce(sum(reserve_bytes),0) FROM operations WHERE reserve_bytes>0 AND id<>?1)"
	}
	if err := tx.QueryRow(query, id).Scan(&used); err != nil {
		return err
	}
	if used > payloadLimit-16 || used < 0 {
		return fmt.Errorf("bad charge %d", used)
	}
	return requireTransition(tx.Exec(`UPDATE operations SET state='succeeded',execution_outcome='succeeded',result='{"success":true}',result_bytes=16,updated=unixepoch('subsec'),
 expires=unixepoch('subsec')+86400,progress=NULL,progress_bytes=0,reserve_bytes=0,ack_pending=0 WHERE id=? AND state='running'`, id))
}

func TestQuotaCandidateInvariant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operations.sqlite3")
	j, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { j.close() }()
	exec := func(q string) {
		t.Helper()
		if _, err := j.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	verify := func() {
		t.Helper()
		tx, e := j.db.Begin()
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback()
		a, e := measure(tx)
		if e != nil {
			t.Fatal(e)
		}
		b, e := pilotUsage(tx)
		if e != nil || a != b || a.reason() != b.reason() {
			t.Fatalf("%+v %+v %v", a, b, e)
		}
	}
	exec(payloadCounter)
	exec(`INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,expires,result_bytes)
 VALUES('a','a','a','f','t','succeeded',1,1,unixepoch('subsec')+0.25,64000000),('b','b','b','f','t','running',1,1,NULL,16)`)
	verify()
	exec("BEGIN; UPDATE operations SET result_bytes=10; DELETE FROM operations; ROLLBACK")
	verify()
	time.Sleep(300 * time.Millisecond)
	verify()
	exec("BEGIN; UPDATE operations SET result_bytes=0 WHERE id='a'; ROLLBACK")
	verify()
	if _, err := j.sweep(); err != nil {
		t.Fatal(err)
	}
	verify()
	exec("UPDATE quota_bytes SET n=1")
	verify()
	exec("DROP TRIGGER q_insert")
	verify()
	exec("DROP TABLE quota_bytes")
	verify()
	// Another SQLite connection bypasses the TEMP triggers. Its commit
	// must invalidate data_version and force a fresh exact decision.
	exec("DROP TRIGGER q_change; DROP TRIGGER q_delete")
	exec(payloadCounter)
	external, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = external.Exec("UPDATE operations SET result_bytes=65000000 WHERE id='b'")
	external.Close()
	if err != nil {
		t.Fatal(err)
	}
	verify()
	j.close()
	j, err = openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	verify()
	exec(payloadCounter)
	verify()
}

type quotaTiming [3][]int64

func quotaPair(a []int64) string {
	slices.Sort(a)
	return fmt.Sprintf("%d/%d", a[(len(a)-1)/2], a[(95*len(a)-1)/100])
}
func TestQuotaPilot(t *testing.T) {
	if os.Getenv("TOOLKIT_QUOTA_PILOT") != "1" {
		t.Skip("opt-in isolated SQLite measurement")
	}
	for _, dvc := range []bool{false, true} {
		for _, n := range []int{100, 10000, 50000, 90000} {
			j := admissionJournal(t)
			if dvc {
				j = testDVCHub(t).j
			}
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := j.db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<?)
 INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,expires,result,result_bytes)
 SELECT printf('%036d',n),'example',printf('%036d',n),printf('%064d',n),'execute_query','succeeded',1,1,unixepoch()+3600,'{"success":true,"data":1}',25 FROM seq`, n)
			exec(`INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,reserve_bytes)
 VALUES('a','a','a','f','t','running',1,1,4194304),('b','b','b','f','t','running',1,1,4194304)`)
			for _, stage := range []string{"live", "swept"} {
				if stage == "swept" {
					exec("UPDATE operations SET state='result_expired',result=NULL,result_bytes=0,expires=0 WHERE state='succeeded'")
				}
				for series := 1; series <= 3; series++ {
					for _, fast := range []bool{series%2 == 0, series%2 != 0} {
						if fast {
							exec(payloadCounter)
						}
						var wg sync.WaitGroup
						var timings [2]quotaTiming
						for i, id := range []string{"a", "b"} {
							wg.Go(func() {
								for k := 0; k < 13; k++ {
									start := time.Now()
									tx, e := j.db.Begin()
									if e != nil {
										t.Error(e)
										return
									}
									ready := time.Now()
									fn := measure
									if fast {
										fn = pilotUsage
									}
									u, e := fn(tx)
									reserved := time.Now()
									if e != nil || u.reason() != "" || u.keys != int64(n+2) || u.payload != map[string]int64{"live": int64(n * 25), "swept": 0}[stage] {
										tx.Rollback()
										t.Error(u, e)
										return
									}
									e = pilotComplete(tx, id, fast)
									end := time.Now()
									// No commit IO: compare the quota check and row transition.
									if err := tx.Rollback(); err != nil || e != nil {
										t.Error(e, err)
										return
									}
									if k >= 2 {
										for a, dt := range []time.Duration{ready.Sub(start), reserved.Sub(ready), end.Sub(reserved)} {
											timings[i][a] = append(timings[i][a], dt.Microseconds())
										}
									}
								}
							})
						}
						wg.Wait()
						if t.Failed() {
							return
						}
						both := func(i int) string { return quotaPair(append(timings[0][i], timings[1][i]...)) }
						t.Logf("quota %t %d %s %d %t %s %s %s", dvc, n, stage, series, fast, both(0), both(1), both(2))
						if fast {
							exec("DROP TRIGGER q_insert; DROP TRIGGER q_delete; DROP TRIGGER q_change; DROP TABLE quota_bytes")
						}
					}
				}
			}
		}
	}
}
