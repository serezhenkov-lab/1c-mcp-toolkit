package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

// Hold the one connection without stalling either transport. The test clock
// advances only after the submitter has attempted its first SQL query.
func heldLookup(t *testing.T, j *journal, issue func(context.Context) object, tick func(), mode string, limit time.Duration) {
	t.Helper()
	conn, err := j.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	before := j.db.Stats().WaitCount
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type result struct {
		body    object
		elapsed time.Duration
	}
	ch := make(chan result, 1)
	start := time.Now()
	go func() {
		v := issue(ctx)
		ch <- result{v, time.Since(start)}
	}()
	synctest.Wait()
	if j.db.Stats().WaitCount <= before {
		t.Fatal("fixture did not reach the blocked journal")
	}
	duration := startBudget + time.Second
	want := startExpired
	if limit == admissionWait {
		want = "channel_busy"
	}
	if mode == "cancel" {
		time.Sleep(time.Second)
		cancel()
		duration = admissionWait
		limit, want = time.Second, "timeout"
	}
	for elapsed := time.Duration(0); elapsed < duration; {
		d := min(5*time.Second, duration-elapsed)
		time.Sleep(d)
		elapsed += d
		tick()
	}
	synctest.Wait()
	waiting := len(ch) == 0
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	got := <-ch
	synctest.Wait()
	t.Logf("connection held %s, returned at %s with %v", time.Since(start), got.elapsed, got.body["error"])
	if waiting || got.elapsed != limit || got.body["error"] != want || got.body["operation_id"] != nil {
		t.Fatalf("lookup bypassed cancellation or exceeded %s: %+v", limit, got)
	}
}

func TestAdmissionLookupDVC(t *testing.T) {
	for _, mode := range []string{"cancel", "expire"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := testDVCHub(t)
				m := testHello()
				m.Tools = append(m.Tools, "execute_code")
				w := localDVC(t, h)
				gen := boundDVC(t, h, w, m, nil)
				readyDVC(t, h, w, gen)
				r := h.routes[m.Channel]
				ping := func() {
					sendDVC(t, w, dPing, object{"generation": gen, "nonce": m.Instance})
					receiveDVC(t, w, dPong)
				}
				heldLookup(t, h.j, func(ctx context.Context) object {
					return r.invoke(ctx, "execute_code_operation", object{"code": "Результат = 85;", "request_id": "delayed", "wait_timeout_ms": json.Number("0")})
				}, ping, mode, admissionWait)
				ping()
				dispatchCount(t, h.j, "SELECT count(*) FROM dvc_delivery", 0)
			})
		})
	}
}

func TestAdmissionLookupLocal(t *testing.T) {
	for _, transport := range []string{"http", "file"} {
		for _, entry := range []string{"local", "linked"} {
			for _, mode := range []string{"cancel", "expire"} {
				t.Run(transport+"/"+entry+"/"+mode, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						var l *lane
						var j *journal
						tick := func() {}
						if transport == "file" {
							l, j = dispatchFixture(t, t.TempDir())
							l.fileChannel = true
						} else {
							l, j = newLane("alpha"), admissionJournal(t)
							tick = func() { l.legacy() }
							tick()
						}
						var route *dvcRoute
						blocked := j
						if entry == "linked" {
							route = &dvcRoute{name: l.name, h: testDVCHub(t), binding: uuid.NewString()}
							blocked = route.h.j
						}
						heldLookup(t, blocked, func(ctx context.Context) object {
							if route != nil {
								ctx = context.WithValue(ctx, protectedReader{}, route)
							}
							v, err := j.submit(ctx, l, lookupArgs{Code: "Результат = 85;", ExecutionContext: "server", RequestID: "delayed"})
							if err != nil {
								return failure(err.Error())
							}
							return v
						}, tick, mode, startBudget)
						if transport == "file" {
							files, err := filepath.Glob(filepath.Join(l.directory, "*.request.json"))
							if err != nil || len(files) != 0 {
								t.Errorf("unexpected executable files=%d err=%v", len(files), err)
							}
						} else {
							ctx, cancel := context.WithCancel(t.Context())
							cancel()
							if req, issued := l.poll(ctx, ""); issued {
								t.Errorf("unexpected HTTP dispatch, remaining_ms=%d", l.remaining(req["id"].(string)))
							}
						}
						dispatchCount(t, j, "SELECT count(*) FROM operations", 0)
						if l.queuedLocked() != 0 || l.retryLookup.Load() {
							t.Fatal("local admission leaked")
						}
					})
				})
			}
		}
	}
}

func TestAdmissionLookupCapacity(t *testing.T) {
	for _, transport := range []string{"http", "dvc"} {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var j *journal
				var submit func(context.Context, string) object
				var checkStatus func()
				var id any
				slots, busy := maxQueuedCommands, queueFull
				const code = "Результат = 85;"
				if transport == "dvc" {
					h := testDVCHub(t)
					j = h.j
					m := testHello()
					m.Tools = append(m.Tools, "execute_code")
					w := localDVC(t, h)
					gen := boundDVC(t, h, w, m, nil)
					readyDVC(t, h, w, gen)
					r := h.routes[m.Channel]
					slots, busy = 1, "channel_busy"
					submit = func(ctx context.Context, key string) object {
						return r.invoke(ctx, "execute_code_operation", object{"request_id": key, "code": code, "wait_timeout_ms": json.Number("0")})
					}
					id = submit(t.Context(), "prior")["operation_id"]
					req := receiveDVC(t, w, dRequest)
					event := keyDVC(req)
					event["generation"], event["state"] = gen, "running"
					sendDVC(t, w, dState, event)
					resultDVC(t, w, gen, req, "85")
					readyDVC(t, h, w, gen)
					checkStatus = func() {
						status := r.invoke(t.Context(), "get_channel_status", object{})
						if !r.occupied.Load() || status["success"] != true || status["can_dispatch"] != false || status["reason"] != "channel_busy" || r.monitorSnapshot(false)["can_dispatch"] != false {
							t.Fatal("incorrect DVC status during lookup", status)
						}
					}
				} else {
					j = admissionJournal(t)
					l := newLane("alpha")
					l.legacy()
					submit = func(ctx context.Context, key string) object {
						out, err := j.submit(ctx, l, lookupArgs{Code: code, ExecutionContext: "server", RequestID: key})
						if err != nil {
							return failure(err.Error())
						}
						return out
					}
					id = submit(t.Context(), "prior")["operation_id"]
					if _, ok := l.poll(t.Context(), ""); !ok || !l.finish(object{"id": id, "success": true}, "") {
						t.Fatal("seed result")
					}
					checkStatus = func() {
						if l.channelStatus()["queued_count"] != slots {
							t.Fatal("missing local admissions")
						}
					}
				}
				conn, err := j.db.Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				before := j.db.Stats().WaitCount
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				waiting := make(chan object, slots)
				for range slots {
					go func() { waiting <- submit(ctx, uuid.NewString()) }()
				}
				synctest.Wait()
				checkStatus()
				retry := make(chan object, 1)
				go func() { retry <- submit(t.Context(), "prior") }()
				synctest.Wait()
				start := time.Now()
				if got := submit(t.Context(), "excess"); got["error"] != busy || !time.Now().Equal(start) {
					t.Fatal("extra lookup entered the journal", got)
				}
				if n := j.db.Stats().WaitCount - before; n != int64(slots+1) {
					t.Fatalf("%d SQL waiters, want %d", n, slots+1)
				}
				cancel()
				synctest.Wait()
				for range slots {
					if got := <-waiting; got["error"] != "timeout" {
						t.Fatal(got)
					}
				}
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
				if got := <-retry; got["operation_id"] != id || got["status"] != "succeeded" {
					t.Fatal("lost old key", got)
				}
				dispatchCount(t, j, "SELECT count(*) FROM operations", 1)
			})
		})
	}
}

func TestAdmissionLookupGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := testDVCHub(t)
		r := &dvcRoute{name: "alpha", binding: uuid.NewString(), h: h, ready: true, active: &dvcSession{gen: uuid.NewString()}}
		conn, err := h.j.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		before := h.j.db.Stats().WaitCount
		result := make(chan object, 1)
		go func() {
			result <- r.invoke(t.Context(), "execute_code_operation", object{"request_id": "delayed", "code": "Результат = 85;", "wait_timeout_ms": json.Number("0")})
		}()
		synctest.Wait()
		if h.j.db.Stats().WaitCount <= before {
			t.Fatal("request missed the lookup barrier")
		}
		// Replace only the session while keeping the channel and binding.
		replacement := &dvcSession{gen: uuid.NewString(), tools: []string{"execute_code"}, w: &dvcWire{lim: dvcMax}, submit: make(chan *dvcCall)}
		r.mu.Lock()
		r.active = replacement
		r.mu.Unlock()
		if err = conn.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case out := <-result:
			if out["error"] != "consumer_unavailable" {
				t.Fatal(out)
			}
		case c := <-replacement.submit:
			c.reserved <- "not_dispatched"
			t.Fatal("delayed request transferred to new DVC session")
		}
		dispatchCount(t, h.j, "SELECT count(*) FROM operations", 0)
	})
}

func TestAdmissionLookupCrossJournalLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, l := admissionJournal(t), newLane("alpha")
		l.legacy()
		j.cross = &channelOperations{hub: testDVCHub(t)}
		lock, reason := j.cross.guard(t.Context(), l.name, "one", j.cross.hub.j)
		if reason != "" {
			t.Fatal(reason)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan object, 1)
		go func() {
			out, err := j.submit(ctx, l, lookupArgs{RequestID: "one", Code: "Результат = 85;", ExecutionContext: "server"})
			if err != nil {
				out = failure(err.Error())
			}
			done <- out
		}()
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("same-key guard did not serialize admissions")
		}
		cancel()
		synctest.Wait()
		wasBlocked := len(done) == 0
		lock()
		if got := <-done; wasBlocked || got["error"] != "timeout" {
			t.Fatal("cancelled cross-journal admission", got)
		}
		dispatchCount(t, j, "SELECT count(*) FROM operations", 0)
		lock, reason = j.cross.guard(t.Context(), l.name, "one", j.cross.hub.j)
		defer lock()
		if reason != "" {
			t.Fatal(reason)
		}
	})
}
