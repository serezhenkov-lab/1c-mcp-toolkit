package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

type object = map[string]any

type job struct {
	admitted    bool
	forms       map[string]string
	resultLease string
	trace       *callTrace
	started     time.Time
	stage       string
	completed   chan struct{}
	id          string
	tool        string
	journal     *journal
	epoch       uint64
	deadline    time.Time
	args        object
	done        chan object
	dispatched  bool
}

func (j *job) wire() object {
	out := object{"id": j.id, "tool": j.tool, "params": j.args}
	if j.journal != nil {
		out["lifecycle_version"] = 1
		out["lifecycle_progress_version"] = 1
	}
	return out
}

type lane struct {
	fileJournal                   *fileJournalTarget
	pendingAdmissions             int
	retryLookup                   atomic.Bool
	legacyInstance, legacyAttempt string

	debugger       *fileDebugger
	httpDebug      *httpDebugger       // protected by mutex, scoped to a single form lease
	registration   channelRegistration // protected by mutex
	configuredHTTP bool
	pendingHTTP    string
	httpJournal    *journal
	httpReport     formReport
	httpDetails    formDetails
	lastConnection lastConnection

	retired       bool
	parked        bool // protected endpoint owns this name
	resetting     bool
	lastReset     string
	stopFiles     context.CancelFunc
	monitor       *proxyMonitor
	publication   toolPublication        // protected by mutex
	catalogIndex  map[string]*definition // immutable, associated with publication
	fileChannel   bool                   // immutable once published to the router
	diag          fileDiagnostics
	presence      presenceSnapshot
	clockRequest  *clockRequest // protected by mutex, serviced by observeForms
	ctx           context.Context
	available     atomic.Bool
	lastSeen      time.Time
	observed      time.Time
	connection    object
	name          string
	directory     string
	files         *journal
	host          *hostOwner
	hostReleased  bool
	epoch         uint64
	mutex         sync.Mutex
	owner         sync.Mutex // serializes disk decisions per file channel, never used by status
	localRecovery bool
	restricted    string
	changed       chan struct{}
	history       string
	nextAudit     time.Time
	blocked       bool
	active        *job
	control       *job
	restartSent   bool
	ready         chan struct{}
	slot          chan struct{}
}

func newLane(name string) *lane {
	return &lane{changed: make(chan struct{}), ctx: context.Background(), name: name, ready: make(chan struct{}, 1), slot: make(chan struct{}, 1)}
}

func (l *lane) removeLocked(j *job) {
	if l.control == j {
		l.control = nil
	} else if l.active == j {
		l.active = nil
		<-l.slot
	} else {
		return
	}
	close(j.completed)
}
func (l *lane) findLocked(id string) *job {
	if l.active != nil && l.active.id == id {
		return l.active
	}
	if l.control != nil && l.control.id == id {
		return l.control
	}
	return nil
}

func (l *lane) isBlocked() bool {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.blocked
}

func (l *lane) send(ctx context.Context, j *job) (object, error) {
	j.trace.event(callEvent{Job: j.id, Stage: "queued"})
	if deadline, ok := ctx.Deadline(); ok && (j.deadline.IsZero() || deadline.Before(j.deadline)) {
		j.deadline = deadline
	}
	{
		l.mutex.Lock()
		reserved := j.admitted
		l.releaseAdmissionLocked(j)
		if err := ctx.Err(); err != nil {
			l.mutex.Unlock()
			return nil, err
		}
		if !reserved && l.queuedLocked() >= maxQueuedCommands {
			l.mutex.Unlock()
			return failure(queueFull), nil
		}
		if reason := l.denied(j); reason != "" {
			l.mutex.Unlock()
			l.refused(j.id, reason)
			return failure(reason), nil
		}
		if l.diag.waiters == nil {
			l.diag.waiters = make(map[*job]time.Time)
		}
		l.diag.waiters[j] = time.Now()
		l.mutex.Unlock()
		defer func() { l.mutex.Lock(); delete(l.diag.waiters, j); l.mutex.Unlock() }()
	}
	var tick <-chan time.Time
	if j.tool == "restart_1c_session" {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		tick = ticker.C
	}
	for {
		l.mutex.Lock()
		reason := l.denied(j)
		changed := l.changed
		l.mutex.Unlock()
		if reason != "" {
			l.refused(j.id, reason)
			return failure(reason), nil
		}
		control := false
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
			continue
		case l.slot <- struct{}{}:
		case <-tick:
			control = true
		}
		l.owner.Lock()
		l.mutex.Lock()
		reason = l.denied(j)
		if reason == "" && !l.targetPresentLocked(j, time.Now()) {
			reason = "consumer_changed"
		}
		if ctx.Err() != nil || reason != "" {
			l.mutex.Unlock()
			l.owner.Unlock()
			if !control {
				<-l.slot
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			l.refused(j.id, reason)
			return failure(reason), nil
		}
		if control {
			a := l.active
			if a == nil || !a.dispatched || l.restartSent || l.control != nil || a.tool == "restart_1c_session" || a.tool == "close_1c_session" {
				l.mutex.Unlock()
				l.owner.Unlock()
				continue
			}
			if l.directory != "" {
				path := filepath.Join(l.directory, a.id+".running")
				l.mutex.Unlock()
				_, err := os.Stat(path)
				l.mutex.Lock()
				if err != nil || l.active != a {
					l.mutex.Unlock()
					l.owner.Unlock()
					continue
				}
			}
			l.control = j
			l.restartSent = true
		} else {
			if l.control != nil {
				done := l.control.completed
				l.mutex.Unlock()
				l.owner.Unlock()
				<-l.slot
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-changed:
				case <-done:
				}
				continue
			}
			l.active = j
			l.restartSent = false
		}
		delete(l.diag.waiters, j)
		j.started = time.Now()
		j.trace.event(callEvent{Stage: "publishing"})
		if l.fileChannel && j.deadline.IsZero() {
			j.deadline = j.started.Add(180 * time.Second)
		}
		j.stage = "publishing"
		j.completed = make(chan struct{})
		break
	}
	if l.directory != "" {
		l.diag.ioSince = time.Now()
		l.mutex.Unlock()
		err := l.dispatch(ctx, j, moveRequest)
		l.mutex.Lock()
		l.diag.ioSince = time.Time{}
		if err != nil {
			cancelled := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
			if !cancelled {
				l.diag.reason = "publication_failed"
				l.gateLocked(true, l.restricted)
			}
			l.removeLocked(j)
			l.mutex.Unlock()
			l.owner.Unlock()
			if cancelled {
				return nil, err
			}
			return failure("operation_store_unavailable"), nil
		}
		j.dispatched = true
		j.stage = "published"
	} else {
		select {
		case l.ready <- struct{}{}:
		default:
		}
	}
	l.mutex.Unlock()
	l.owner.Unlock()
	select {
	case reply := <-j.done:
		return reply, nil
	case <-ctx.Done():
		l.mutex.Lock()
		issued := j.dispatched
		if (l.active == j || l.control == j) && !j.dispatched {
			l.removeLocked(j)
		}
		l.mutex.Unlock()
		if j.journal != nil && issued {
			// The start deadline is not a cancellation after possible delivery.
			// Late replies are processed by finishFrom or the file reconciler.
			return nil, nil
		}
		return nil, fmt.Errorf("command timed out or cancelled: %w", ctx.Err())
	}
}

func (l *lane) poll(ctx context.Context, lease string) (object, bool) {
	l.mutex.Lock()
	epoch := l.epoch
	l.mutex.Unlock()
	return l.pollEpoch(ctx, lease, epoch)
}
func (l *lane) pollEpoch(ctx context.Context, lease string, epoch uint64) (object, bool) {
	return l.pollForm(ctx, lease, epoch, "", "", false)
}

func (l *lane) pollForm(ctx context.Context, lease string, epoch uint64, instance, receipt string, requireReceipt bool) (object, bool) {
	return l.pollHTTP(ctx, lease, epoch, instance, receipt, requireReceipt, false)
}

func (l *lane) pollHTTP(ctx context.Context, lease string, epoch uint64, instance, receipt string, requireReceipt, allowReplay bool) (object, bool) {
	for {
		l.mutex.Lock()
		if receipt != "" && l.registration.forms[instance].receipt != receipt {
			l.mutex.Unlock()
			return nil, false
		}
		if l.epoch != epoch || l.resetting || l.retired || l.parked {
			l.mutex.Unlock()
			return nil, false
		}
		changed := l.changed
		if (l.host != nil && l.host.lease != lease) || (l.host == nil && lease != "") {
			l.mutex.Unlock()
			return nil, false
		}
		j := l.control
		if j == nil || j.dispatched {
			j = l.active
		}
		if j != nil && !j.dispatched {
			now := time.Now()
			reason := ""
			switch {
			case !j.deadline.IsZero() && !now.Before(j.deadline):
				reason = startExpired
			case j.epoch != l.epoch || !l.targetPresentLocked(j, now):
				reason = "consumer_changed"
			case j.forms != nil && (receipt == "" || j.forms[instance] != receipt):
				// A different, still live form from the original set can poll.
				l.mutex.Unlock()
				return nil, false
			default:
				reason = l.permissionLocked(j.tool, j.args, now)
			}
			if reason != "" {
				j.done <- failure(reason)
				l.removeLocked(j)
				l.mutex.Unlock()
				return nil, false
			}
			replay := allowReplay && requireReceipt && receipt != "" && j.journal != nil
			if j.journal != nil {
				if requireReceipt {
					j.resultLease = receipt
				}
				if err := j.journal.dispatchHTTPResult(l.name, j.id, j.resultLease, replay); err != nil {
					j.done <- failure("operation_store_unavailable")
					l.removeLocked(j)
					l.mutex.Unlock()
					return nil, false
				}
				// SQLite may have waited behind another writer. We still hold
				// the lane lock and have not exposed a single byte to the poll.
				if !j.deadline.IsZero() && !time.Now().Before(j.deadline) {
					reason := startExpired
					if err := j.journal.expireUnsentHTTP(l.name, j.id, j.resultLease); err != nil {
						l.gateLocked(true, "")
						reason = "operation_store_unavailable"
					}
					j.done <- failure(reason)
					l.removeLocked(j)
					l.mutex.Unlock()
					return nil, false
				}
			}
			if requireReceipt {
				if j.journal != nil && receipt != "" {
					l.pendingHTTP = j.id
					l.httpJournal = j.journal
				}
				j.resultLease = receipt
			}
			j.dispatched = true
			j.trace.event(callEvent{Stage: "dispatched"})
			l.mutex.Unlock()
			body := j.wire()
			if replay {
				body["result_receipt_version"] = 1
			}
			return body, true
		}
		l.mutex.Unlock()
		select {
		case <-l.ready:
		case <-changed:
		case <-ctx.Done():
			return nil, false
		}
	}
}

func (l *lane) finish(body object, lease string) bool {
	return l.finishFrom(body, lease, "")
}

func (l *lane) finishFrom(body object, lease, receipt string) bool {
	return l.finishHTTPResult(body, lease, receipt, nil, nil)
}

func (l *lane) finishHTTPResult(body object, lease, receipt string, rawDigest []byte, store *journal) bool {
	id, _ := body["id"].(string)
	if _, ok := body["success"].(bool); !ok {
		return false
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.resetting && !l.fileChannel {
		return false
	}
	if (l.host != nil && l.host.lease != lease) || (l.host == nil && lease != "") {
		return false
	}
	j := l.findLocked(id)
	if j == nil && id != "" && lease == "" && receipt != "" && !l.parked && !l.retired && !l.fileChannel && l.files == nil {
		if _, event := body["lifecycle_event"]; event {
			return false
		}
		if id != l.pendingHTTP || l.httpJournal == nil {
			return store.acknowledgeHTTP(l.name, id, receipt, rawDigest)
		}
		delete(body, "id")
		if l.httpJournal.finishHTTPResult(l.name, id, receipt, body, true, rawDigest) != nil {
			return false
		}
		l.pendingHTTP = ""
		l.recordLateHTTP(id, body)
		return true
	}
	if j == nil || !j.dispatched || j.resultLease != receipt {
		return false
	}
	if _, event := body["lifecycle_event"]; event {
		if j.journal == nil || !j.journal.observe(id, body) {
			return false
		}
		j.trace.event(lifecycleEvent(body))
		return true
	}
	delete(body, "id")
	if l.files != nil {
		return false
	}
	if j.journal != nil {
		if receipt != "" {
			if j.journal.finishHTTPResult(l.name, id, receipt, body, false, rawDigest) != nil {
				return false
			}
			l.pendingHTTP = ""
		} else if err := j.journal.finish(id, body); err != nil {
			return false
		}
	}

	j.trace.event(committedReceipt(body, j.journal != nil))
	formatExecutionTime(body)
	j.done <- body
	l.removeLocked(j)
	return true
}

// A late POST has no live trace. Only the original submission has this job
// identifier in the local HTTP history. Status reads only share the operation.
func (l *lane) recordLateHTTP(id string, body object) {
	m := l.monitor
	if m == nil || m.history == nil || !canonical(id) {
		return
	}
	c, ok := m.visible()[l.name]
	if !ok || c.obsolete || c.dvc != nil || c.Connection != "http" {
		return
	}
	e := committedReceipt(body, true)
	e.Channel, e.sourceKey, e.Job = l.name, c.storageKey(l.name), id
	e.Operation, e.OperationState = id, e.ExecutionOutcome
	m.history.enqueue(e)
}

func lockDir(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "proxy.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("another owner holds %s: %w", dir, err)
	}
	return f, nil
}

func publish(path string, body object) error {
	temp, _, err := stageJSON(filepath.Dir(path), body)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	return retrySharing(func() error { return os.Rename(temp, path) })
}

func stageJSON(dir string, body object) (string, []byte, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return "", nil, err
	}
	data = append(data, '\n')
	f, err := os.CreateTemp(dir, ".publish-*.tmp")
	if err != nil {
		return "", nil, err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", nil, err
	}
	return f.Name(), data, nil
}

// A 1C FileStream over RDP can briefly deny replacement or deletion.
func retrySharing(action func() error) error {
	for attempt := 0; ; attempt++ {
		err := action()
		if attempt == 49 || (!errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_LOCK_VIOLATION)) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func removeFile(path string) error {
	return retrySharing(func() error { return os.Remove(path) })
}
func readBytes(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("JSON size limit")
	}
	return data, nil
}
func readObject(path string, limit int64) (object, error) {
	data, err := readBytes(path, limit)
	if err != nil {
		return nil, err
	}
	return decodeObject(data)
}
func decodeObject(data []byte) (object, error) {
	var body object
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("trailing JSON")
	}
	return body, nil
}

func (l *lane) startSession(root string, j *journal) error {
	if err := j.checkOutstanding(l.name); err != nil {
		return err
	}
	dir := filepath.Join(root, l.name)
	current := filepath.Join(dir, "current.json")
	var previous string
	body, err := readObject(current, 4096)
	if err == nil {
		sid, _ := body["session"].(string)
		parsed, e := uuid.Parse(sid)
		if e != nil || parsed.String() != sid || body["channel"] != l.name || body["version"] != json.Number("1") {
			return errors.New("invalid current.json")
		}
		prev := filepath.Join(dir, sid)
		fi, e := os.Lstat(prev)
		if e != nil {
			return e
		}
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return errors.New("invalid session directory")
		}
		fence, e := recoverSession(dir, sid, body, j)
		if e != nil {
			return e
		}
		if fence != 0 {
			defer windows.CloseHandle(fence)
		}
		previous = prev
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	sid := uuid.NewString()
	session := filepath.Join(dir, sid)
	if err = os.Mkdir(session, 0700); err != nil {
		return err
	}
	if err = publish(filepath.Join(session, "session.json"), object{"version": 1, "channel": l.name, "file_ack_version": 1}); err != nil {
		return err
	}
	if err = publish(current, object{"version": 1, "channel": l.name, "session": sid}); err != nil {
		return err
	}
	if previous != "" {
		// Publish a complete replacement before retiring the old marker. The
		// only writer of new requests holds proxy.lock throughout this switch.
		if err = removeFile(filepath.Join(previous, "session.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := j.bindSession(l.name, sid); err != nil {
		return err
	}
	l.mutex.Lock()
	l.directory = session
	l.files = j
	l.mutex.Unlock()
	return nil
}
