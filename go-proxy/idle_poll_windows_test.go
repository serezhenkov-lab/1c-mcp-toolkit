package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

// Test only. There is no production switch to change the polling interval.
const (
	idleFast = 100 * time.Millisecond
	idleSlow = 400 * time.Millisecond
)

type idlePolicy string

const (
	fixedPoll      idlePolicy = "fixed"
	singleSnapshot idlePolicy = "snapshot"
	wakeOnDispatch idlePolicy = "adaptive"
)

// Wait longer only after two consecutive scans with no outstanding work.
// A lost signal must not stop collection. Any error uses the existing backoff.
func (p idlePolicy) serve(ctx context.Context, root string, j *journal, l *lane, wake <-chan struct{}) {
	if p == fixedPoll {
		l.serveFiles(ctx, root, j)
		return
	}
	quiet := 0
	for ctx.Err() == nil {
		var pass fileCycleSnapshot
		err := l.reconcileFiles(root, j, &pass)
		delay := idleFast
		l.mutex.Lock()
		idle := l.active == nil && l.control == nil && !l.blocked && !l.resetting && l.restricted == "" && len(pass.records) == 0
		l.mutex.Unlock()
		switch {
		case err != nil:
			delay, quiet = time.Second, 0
		case p == wakeOnDispatch && idle:
			quiet++
			if quiet >= 2 {
				delay = idleSlow
			}
		default:
			quiet = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		case <-wake:
			quiet = 0
		}
	}
}

// Count actual database/sql calls at the driver boundary. No SQL text,
// parameters or results are recorded. The journal still has one connection.
type idleConnector struct {
	base  driver.Driver
	path  string
	calls atomic.Uint64
}

func (c *idleConnector) Driver() driver.Driver { return c.base }
func (c *idleConnector) Connect(context.Context) (driver.Conn, error) {
	raw, err := c.base.Open(c.path)
	if err != nil {
		return nil, err
	}
	return &idleConn{raw, &c.calls}, nil
}

type idleConn struct {
	driver.Conn
	calls *atomic.Uint64
}

func (c *idleConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.calls.Add(1)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}
func (c *idleConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.calls.Add(1)
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}
func (c *idleConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, options)
}

type idleRig struct {
	root       string
	j          *journal
	connector  *idleConnector
	lanes      []*lane
	redirected bool
	issued     int
}

func idleFixture(t *testing.T, n int) *idleRig {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "operations.sqlite3")
	j, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.close)
	c := &idleConnector{base: j.db.Driver(), path: path}
	if err = j.db.Close(); err != nil {
		t.Fatal(err)
	}
	j.db = sql.OpenDB(c)
	j.db.SetMaxOpenConns(1)
	if _, err = j.db.Exec("PRAGMA synchronous=FULL; PRAGMA journal_mode=DELETE; PRAGMA max_page_count=32768"); err != nil {
		t.Fatal(err)
	}
	r := &idleRig{root: root, j: j, connector: c}
	for i := 0; i < n; i++ {
		l := newLane(fmt.Sprintf("idle-%02d", i))
		l.fileChannel = true
		if err = os.Mkdir(filepath.Join(root, l.name), 0700); err != nil {
			t.Fatal(err)
		}
		if err = l.reconcile(root, j); err != nil {
			t.Fatal(err)
		}
		r.lanes = append(r.lanes, l)
	}
	return r
}

func (r *idleRig) run(t *testing.T, mode idlePolicy) (chan<- struct{}, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	var notify chan struct{}
	if mode == wakeOnDispatch {
		notify = make(chan struct{}, 1)
	}
	for i, l := range r.lanes {
		var wake <-chan struct{}
		if i == 0 {
			wake = notify
		}
		workers.Go(func() { mode.serve(ctx, r.root, r.j, l, wake) })
	}
	stop := func() { cancel(); workers.Wait() }
	t.Cleanup(stop)
	return notify, stop
}

// Emulate a single publication notification, never a
// response notification. Latency includes the durable publication and reply.
func (r *idleRig) command(t *testing.T, wake chan<- struct{}) time.Duration {
	t.Helper()
	l := r.lanes[0]
	cmd := testRead("ВЫБРАТЬ 1")
	timeout := 4 * time.Second
	if r.redirected {
		r.issued++
		cmd = testRead(fmt.Sprintf("ВЫБРАТЬ %d КАК Контроль", r.issued))
		timeout = 45 * time.Second
	}
	l.mutex.Lock()
	cmd.epoch = l.epoch
	dir := l.directory
	l.mutex.Unlock()
	prefix := filepath.Join(dir, cmd.id)
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	done := make(chan object, 1)
	start := time.Now()
	go func() { out, _ := l.send(ctx, cmd); done <- out }()
	for {
		l.mutex.Lock()
		issued := cmd.dispatched
		l.mutex.Unlock()
		if issued {
			break
		}
		select {
		case <-done:
			t.Fatal("command not published")
		case <-ctx.Done():
			t.Fatal("publication timeout")
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case wake <- struct{}{}:
	default:
	}
	if r.redirected {
		// Only 1C can claim, execute, publish a response and accept its ACK.
		select {
		case out := <-done:
			elapsed := time.Since(start)
			body, err := json.Marshal(out["data"])
			if err != nil || out["success"] != true || string(body) != fmt.Sprintf(`[{"Контроль":%d}]`, r.issued) {
				t.Fatalf("missing, stale or incorrect terminal response #%d", r.issued)
			}
			return elapsed
		case <-ctx.Done():
			t.Fatalf("no terminal response #%d", r.issued)
		}
	}
	if err := os.Rename(prefix+".request.json", prefix+".running"); err != nil {
		t.Fatal(err)
	}
	if err := publish(prefix+".fence.json", object{"version": 1, "channel": l.name, "session": filepath.Base(dir), "id": cmd.id}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if err := publish(prefix+".response.json", object{"id": cmd.id, "success": true, "file_ack_version": 1}); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result["success"] != true {
			t.Fatal("unexpected reply", result)
		}
	case <-ctx.Done():
		t.Fatal("receipt timeout")
	}
	elapsed := time.Since(start)
	// The client can receive the response before the ACK file is published.
	l.owner.Lock()
	l.owner.Unlock()
	ack, err := readObject(prefix+".ack.json", 4096)
	if err != nil || ack["id"] != cmd.id || ack["channel"] != l.name || ack["session"] != filepath.Base(dir) {
		t.Fatal("ack", err)
	}
	if err = os.Rename(prefix+".ack.json", prefix+".ack.received"); err != nil {
		t.Fatal(err)
	}
	return elapsed
}

var idleGetIO = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessIoCounters")

type idleSample struct {
	now time.Time
	cpu time.Duration
	sql uint64
	io  windows.IO_COUNTERS
}

func (r *idleRig) sample(t *testing.T) idleSample {
	t.Helper()
	s := idleSample{now: time.Now(), sql: r.connector.calls.Load()}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &created, &exited, &kernel, &user); err != nil {
		t.Fatal(err)
	}
	ticks := func(v windows.Filetime) uint64 { return uint64(v.HighDateTime)<<32 | uint64(v.LowDateTime) }
	s.cpu = time.Duration(ticks(kernel)+ticks(user)) * 100 * time.Nanosecond
	if ok, _, err := idleGetIO.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&s.io))); ok == 0 {
		t.Fatal(err)
	}
	return s
}

func TestFileIdleMeasurement(t *testing.T) {
	if os.Getenv("TOOLKIT_FILE_IDLE_PILOT") != "1" {
		t.Skip("opt-in local idle polling experiment")
	}
	measureIdle(t, nil)
}

func measureIdle(t *testing.T, live *idleRig) {
	t.Logf("redirected=%t %s, CPUs=%d, GOMAXPROCS=%d", live != nil, runtime.Version(), runtime.NumCPU(), runtime.GOMAXPROCS(0))
	var lanes []*lane
	if live != nil {
		lanes = live.lanes
	}
	policies := []idlePolicy{fixedPoll, singleSnapshot, wakeOnDispatch}
	for round := 0; round < 3; round++ {
		for _, n := range []int{1, 10, 50} {
			for i := range policies {
				p := policies[(round+i)%len(policies)]
				ok := t.Run(fmt.Sprintf("series%d/%d/%s", round+1, n, p), func(t *testing.T) {
					r := live
					if r == nil {
						r = idleFixture(t, n)
					} else {
						r.lanes = lanes[:n]
					}
					wake, stop := r.run(t, p)
					r.command(t, wake)
					time.Sleep(650 * time.Millisecond)
					before := r.sample(t)
					var response []float64
					for _, ms := range []int{510, 570, 460, 550, 490, 610, 525, 590} {
						time.Sleep(time.Duration(ms) * time.Millisecond)
						response = append(response, float64(r.command(t, wake))/1e6)
					}
					after := r.sample(t)
					if live != nil {
						r.waitTerminalACK(t)
					}
					stop()
					if err := r.lanes[0].reconcile(r.root, r.j); err != nil {
						t.Fatal(err)
					}
					want := 9
					if live != nil {
						want = r.issued
					}
					dispatchCount(t, r.j, "SELECT count(*) FROM file_dispatch", want)
					dispatchCount(t, r.j, "SELECT count(*) FROM file_dispatch WHERE state='finished' AND cleaned=1 AND ack_reaped=1", want)
					slices.Sort(response)
					d := after.now.Sub(before.now)
					rate := func(n uint64) float64 { return float64(n) / d.Seconds() }
					t.Logf("idle_result n=%d mode=%s round=%d sec=%.3f cpu=%.3f sql=%.2f read=%.2f write=%.2f other=%.2f ms=%.2f",
						n, p, round+1, d.Seconds(), 100*float64(after.cpu-before.cpu)/float64(d), rate(after.sql-before.sql),
						rate(after.io.ReadOperationCount-before.io.ReadOperationCount), rate(after.io.WriteOperationCount-before.io.WriteOperationCount), rate(after.io.OtherOperationCount-before.io.OtherOperationCount), response)
				})
				if !ok && live != nil {
					t.FailNow()
				}
			}
		}
	}
}

func (r *idleRig) waitTerminalACK(t *testing.T) {
	t.Helper()
	end := time.Now().Add(30 * time.Second)
	for {
		var confirmed int
		if err := r.j.db.QueryRow("SELECT count(*) FROM file_dispatch WHERE state='finished' AND cleaned=1 AND ack_reaped=1").Scan(&confirmed); err != nil {
			t.Fatal(err)
		}
		if confirmed == r.issued {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("terminal confirmed %d of %d receipts", confirmed, r.issued)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A single local test runner on the PC. Its journal stays in t.TempDir().
// A real form on the terminal reads only a fresh subdirectory on the redirected T.
// Never attach to a directory belonging to an existing exchange or reuse a trial.
func TestFileIdleRedirected(t *testing.T) {
	base := os.Getenv("TOOLKIT_RDP_IDLE_ROOT")
	if base == "" {
		t.Skip("opt-in MSTSC file experiment")
	}
	base = filepath.Clean(base)
	if !filepath.IsAbs(base) || filepath.Base(base) != "Terminal" || strings.HasPrefix(base, "\\") {
		t.Fatal("expected local Terminal kit path")
	}
	var manifest struct {
		Trials map[string]struct{ Key, Channel string }
	}
	meta, err := os.ReadFile(filepath.Join(base, "manifest.json"))
	if err != nil || json.Unmarshal(meta, &manifest) != nil {
		t.Fatal("missing trial manifest")
	}
	disk := manifest.Trials["disk"]
	id, err := uuid.Parse(disk.Key)
	if err != nil || strings.ReplaceAll(id.String(), "-", "") != disk.Key || disk.Channel != "test084-"+disk.Key[:12]+"-disk" {
		t.Fatal("wrong kit")
	}
	exchange := filepath.Join(base, "exchange")
	resolved, err := filepath.EvalSymlinks(exchange)
	if err != nil || !strings.EqualFold(resolved, exchange) {
		t.Fatal("existing local exchange without links required")
	}
	r := idleFixture(t, 0)
	r.redirected = true
	benchOnly := os.Getenv("TOOLKIT_RDP_IDLE_BENCH_ONLY") == "1"
	series := "series092"
	if benchOnly {
		series = "series092-bench"
	}
	r.root = filepath.Join(exchange, series)
	if err := os.Mkdir(r.root, 0700); err != nil {
		t.Fatal("dedicated exchange must be new", err)
	}
	key := strings.ReplaceAll(uuid.NewString(), "-", "")
	channel := "test092-" + key[:12]
	for i := 0; i < 50; i++ {
		name := channel
		if i != 0 {
			name += fmt.Sprintf("-%02d", i)
		}
		l := newLane(name)
		l.fileChannel = true
		if err := os.Mkdir(filepath.Join(r.root, name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := l.reconcile(r.root, r.j); err != nil {
			t.Fatal(err)
		}
		r.lanes = append(r.lanes, l)
	}
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(r.root, name), []byte(key), 0600); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(name string) {
		end := time.Now().Add(12 * time.Minute)
		for time.Now().Before(end) {
			data, err := os.ReadFile(filepath.Join(r.root, name))
			if err == nil && string(data) == key {
				return
			}
			time.Sleep(300 * time.Millisecond)
		}
		t.Fatalf("terminal did not confirm %s", name)
	}
	write("pc-ready")
	if benchOnly {
		t.Log("PC ready. BENCH ONLY. Start the measurement client without disconnecting mstsc.")
	} else {
		t.Log("PC ready. Run idle.cmd in the test session.")
	}
	wait("form-ready")
	lanes := r.lanes
	r.lanes = lanes[:1]
	_, stop := r.run(t, wakeOnDispatch)
	time.Sleep(700 * time.Millisecond)
	first := r.command(t, nil) // drop the publication notification
	t.Logf("redirected lost notification %.2f ms (includes first form startup)", float64(first)/1e6)
	r.waitTerminalACK(t)
	stop()
	original := r.lanes[0].directory
	control := "first response after reconnect"
	if benchOnly {
		write("bench-only")
		control = "fixed control without disconnect"
	} else {
		write("cut")
		wait("cut-seen")
		t.Log("Disconnect mstsc without signing out, wait ten seconds and reconnect.")
		wait("resumed")
	}
	_, stop = r.run(t, fixedPoll)
	elapsed := r.command(t, nil)
	t.Logf("redirected %s %.2f ms", control, float64(elapsed)/1e6)
	r.waitTerminalACK(t)
	stop()
	if r.lanes[0].directory != original {
		t.Fatal("session changed")
	}
	write("measuring")
	r.lanes = lanes
	measureIdle(t, r)
	r.lanes = lanes[:1]
	_, stop = r.run(t, fixedPoll)
	r.command(t, nil)
	r.waitTerminalACK(t)
	stop()
	if r.lanes[0].directory != original {
		t.Fatal("unexpected session rotation")
	}
	dispatchCount(t, r.j, "SELECT count(*) FROM file_dispatch", 246)
	dispatchCount(t, r.j, "SELECT count(DISTINCT id) FROM file_dispatch WHERE state='finished' AND cleaned=1 AND ack_reaped=1 AND tool='execute_query'", 246)
	dispatchCount(t, r.j, "SELECT count(DISTINCT session) FROM file_dispatch", 1)
	write("finished")
	wait("confirmed")
	t.Log("Same terminal form and file session. 246 distinct queries and receipts. Returned to fixed polling.")
}

// Local protocol test. No VHD, share, RDP session or real terminal is contacted.
func TestFileIdleTerminalProtocol(t *testing.T) {
	r := idleFixture(t, 1)
	r.redirected = true
	l := r.lanes[0]
	dir := l.directory
	for i, p := range []idlePolicy{wakeOnDispatch, fixedPoll} {
		_, stop := r.run(t, p)
		response := make(chan error, 1)
		go func() { response <- idleMockTerminal(dir, l.name, i+1) }()
		r.command(t, nil)
		if err := <-response; err != nil {
			t.Fatal(err)
		}
		r.waitTerminalACK(t)
		stop()
	}
	dispatchCount(t, r.j, "SELECT count(DISTINCT id) FROM file_dispatch WHERE state='finished' AND cleaned=1 AND ack_reaped=1 AND tool='execute_query'", 2)
	dispatchCount(t, r.j, "SELECT count(DISTINCT session) FROM file_dispatch", 1)
}

func idleMockTerminal(dir, name string, expected int) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		paths, err := filepath.Glob(filepath.Join(dir, "*.request.json"))
		if err != nil {
			return err
		}
		if len(paths) == 0 {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		path := paths[0]
		prefix := strings.TrimSuffix(path, ".request.json")
		id := filepath.Base(prefix)
		request, err := readObject(path, 4096)
		params, _ := json.Marshal(request["params"])
		if err != nil || len(paths) != 1 || request["id"] != id || request["channel"] != name || request["tool"] != "execute_query" || string(params) != fmt.Sprintf(`{"query":"ВЫБРАТЬ %d КАК Контроль"}`, expected) {
			return errors.New("unexpected request")
		}
		if err := os.Rename(path, prefix+".running"); err != nil {
			return err
		}
		if err := publish(prefix+".fence.json", object{"version": 1, "channel": name, "session": filepath.Base(dir), "id": id}); err != nil {
			return err
		}
		if err := publish(prefix+".response.json", object{"id": id, "success": true, "data": []object{{"Контроль": expected}}, "file_ack_version": 1}); err != nil {
			return err
		}
		for time.Now().Before(deadline) {
			ack, err := readObject(prefix+".ack.json", 4096)
			if err == nil && ack["id"] == id && ack["channel"] == name && ack["session"] == filepath.Base(dir) {
				return os.Rename(prefix+".ack.json", prefix+".ack.received")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return errors.New("terminal exchange timeout")
}

func TestFileIdleFallback(t *testing.T) {
	for _, p := range []idlePolicy{fixedPoll, singleSnapshot, wakeOnDispatch} {
		t.Run(string(p), func(t *testing.T) {
			r := idleFixture(t, 1)
			_, stop := r.run(t, p)
			time.Sleep(220 * time.Millisecond)
			// Deliberately drop the wake-up. Only the fallback timer can help.
			wait := r.command(t, nil)
			stop()
			t.Logf("lost event elapsed %v", wait)
			// Switch back to the unmodified production loop on the same data.
			_, stop = r.run(t, fixedPoll)
			r.command(t, nil)
			stop()
			if err := r.lanes[0].reconcile(r.root, r.j); err != nil {
				t.Fatal(err)
			}
			dispatchCount(t, r.j, "SELECT count(*) FROM file_dispatch", 2)
			dispatchCount(t, r.j, "SELECT count(*) FROM file_dispatch WHERE state='finished' AND cleaned=1 AND ack_reaped=1", 2)
		})
	}
}

func TestFileIdleOldReceipt(t *testing.T) {
	for _, p := range []idlePolicy{fixedPoll, singleSnapshot, wakeOnDispatch} {
		t.Run(string(p), func(t *testing.T) {
			root, l, j := localFixture(t)
			old := l.directory
			scan := func() error {
				if p == fixedPoll {
					return l.reconcile(root, j)
				}
				return l.reconcileFiles(root, j, &fileCycleSnapshot{})
			}
			cmd := testRead("ВЫБРАТЬ 7")
			wait := sendLocal(t, l, cmd, true)
			markClaim(t, l, cmd.id)
			if err := scan(); err != nil || l.directory == old || l.restricted == "" {
				t.Fatal("missing restriction", err)
			}
			expect(t, wait, "error", "delivery_unknown")
			// Simulate an inaccessible exchange without touching any external drive.
			dir := filepath.Dir(old)
			if err := os.Rename(dir, dir+"-away"); err != nil {
				t.Fatal(err)
			}
			if err := scan(); err == nil || !l.isBlocked() {
				t.Fatal("unavailable exchange admitted work")
			}
			if err := os.Rename(dir+"-away", dir); err != nil {
				t.Fatal(err)
			}
			if err := scan(); err != nil || l.restricted == "" {
				t.Fatal("restriction lost on reconnect", err)
			}
			next := testRead("ВЫБРАТЬ 1")
			live := sendLocal(t, l, next, false)
			markClaim(t, l, next.id)
			respond(t, old, cmd.id, true)
			if err := scan(); err != nil || l.restricted != "" || l.active != next {
				t.Fatal("wrong generation", err)
			}
			select {
			case <-live:
				t.Fatal("old response completed the wrong job")
			default:
			}
			respond(t, l.directory, next.id, true)
			if err := scan(); err != nil {
				t.Fatal(err)
			}
			expect(t, live, "success", true)
			dispatchCount(t, j, "SELECT count(*) FROM file_dispatch", 2)
			dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='finished' AND cleaned=1", 2)
			respond(t, old, cmd.id, false)
			l.nextAudit, l.history = time.Time{}, ""
			if err := scan(); !errors.Is(err, invalid) || !l.isBlocked() {
				t.Fatal("conflicting receipt accepted", err)
			}
		})
	}
}
