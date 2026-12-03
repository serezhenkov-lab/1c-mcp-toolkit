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
	completed  chan struct{}
	id         string
	tool       string
	journal    *journal
	epoch      uint64
	deadline   time.Time
	args       object
	done       chan object
	dispatched bool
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
	ctx          context.Context
	available    atomic.Bool
	lastSeen     time.Time
	observed     time.Time
	connection   object
	name         string
	directory    string
	host         *hostOwner
	hostReleased bool
	epoch        uint64
	mutex        sync.Mutex
	blocked      bool
	active       *job
	control      *job
	restartSent  bool
	ready        chan struct{}
	slot         chan struct{}
}

func newLane(name string) *lane {
	return &lane{ctx: context.Background(), name: name, ready: make(chan struct{}, 1), slot: make(chan struct{}, 1)}
}

func (l *lane) block() {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.blocked = true
	l.available.Store(false)
	for _, j := range []*job{l.active, l.control} {
		if j != nil {
			if j.journal != nil {
				j.journal.abandon(j.id, "delivery_unknown")
			}
			j.done <- failure("file_channel_blocked")
			l.removeLocked(j)
		}
	}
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
	if deadline, ok := ctx.Deadline(); ok {
		j.deadline = deadline
	}
	var tick <-chan time.Time
	if j.tool == "restart_1c_session" {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		tick = ticker.C
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case l.slot <- struct{}{}:
			l.mutex.Lock()
			// A restart can outlive the command which it interrupted.
			if l.control != nil {
				controlDone := l.control.completed
				l.mutex.Unlock()
				<-l.slot
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-controlDone:
				}
				continue
			}
			l.active = j
			l.restartSent = false
		case <-tick:
			l.mutex.Lock()
			if l.active == nil || !l.active.dispatched || l.restartSent || l.control != nil || l.active.tool == "restart_1c_session" || l.active.tool == "close_1c_session" {
				l.mutex.Unlock()
				continue
			}
			if l.directory != "" {
				if _, err := os.Stat(filepath.Join(l.directory, l.active.id+".running")); err != nil {
					l.mutex.Unlock()
					continue
				}
			}
			l.control = j
			l.restartSent = true
		}
		break
	}
	j.completed = make(chan struct{})
	if l.epoch != j.epoch || l.blocked {
		reason := "consumer_changed"
		if l.blocked {
			reason = "file_channel_blocked"
		}
		l.removeLocked(j)
		l.mutex.Unlock()
		return failure(reason), nil
	}
	if l.directory != "" {
		if j.journal != nil {
			if err := j.journal.running(j.id); err != nil {
				l.removeLocked(j)
				l.mutex.Unlock()
				return nil, err
			}
		}
		body := j.wire()
		body["channel"] = l.name
		expire := j.deadline
		if expire.IsZero() {
			expire = time.Now().Add(180 * time.Second)
		}
		body["expires_at"] = expire.UTC().Format("20060102150405")
		if err := publish(filepath.Join(l.directory, j.id+".request.json"), body); err != nil {
			l.removeLocked(j)
			l.mutex.Unlock()
			return nil, err
		}
		j.dispatched = true
	} else {
		select {
		case l.ready <- struct{}{}:
		default:
		}
	}
	l.mutex.Unlock()
	select {
	case reply := <-j.done:
		return reply, nil
	case <-ctx.Done():
		l.mutex.Lock()
		if (l.active == j || l.control == j) && !j.dispatched {
			l.removeLocked(j)
		}
		l.mutex.Unlock()
		return nil, fmt.Errorf("command timed out or cancelled: %w", ctx.Err())
	}
}

func (l *lane) poll(ctx context.Context, lease string) (object, bool) {
	for {
		l.mutex.Lock()
		if (l.host != nil && l.host.lease != lease) || (l.host == nil && lease != "") {
			l.mutex.Unlock()
			return nil, false
		}
		j := l.control
		if j == nil || j.dispatched {
			j = l.active
		}
		if j != nil && !j.dispatched {
			if j.journal != nil {
				if err := j.journal.running(j.id); err != nil {
					j.done <- failure("operation_store_unavailable")
					l.removeLocked(j)
					l.mutex.Unlock()
					return nil, false
				}
			}
			j.dispatched = true
			l.mutex.Unlock()
			return j.wire(), true
		}
		l.mutex.Unlock()
		select {
		case <-l.ready:
		case <-ctx.Done():
			return nil, false
		}
	}
}

func (l *lane) finish(body object, lease string) bool {
	id, _ := body["id"].(string)
	if _, ok := body["success"].(bool); !ok {
		return false
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if (l.host != nil && l.host.lease != lease) || (l.host == nil && lease != "") {
		return false
	}
	j := l.findLocked(id)
	if j == nil || !j.dispatched {
		return false
	}
	if _, event := body["lifecycle_event"]; event {
		return j.journal != nil && j.journal.observe(id, body)
	}
	delete(body, "id")
	if j.journal != nil {
		if err := j.journal.finish(id, body); err != nil {
			return false
		}
	}

	if ms, ok := body["execution_ms"]; ok {
		body["diagnostics"] = object{"execution_ms": ms}
		delete(body, "execution_ms")
	}
	j.done <- body
	l.removeLocked(j)
	return true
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
	f, err := os.CreateTemp(filepath.Dir(path), ".publish-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(body)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return retrySharing(func() error { return os.Rename(f.Name(), path) })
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
func readObject(path string, limit int64) (object, error) {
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
	var body object
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})))
	dec.UseNumber()
	if err = dec.Decode(&body); err != nil {
		return nil, err
	}
	if err = dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("trailing JSON")
	}
	return body, nil
}

func (l *lane) startSession(root string, j *journal) error {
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
	if err = publish(filepath.Join(session, "session.json"), object{"version": 1, "channel": l.name}); err != nil {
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
	l.directory = session
	return nil
}

func (l *lane) collect(ctx context.Context) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		l.mutex.Lock()
		jobs := [2]*job{l.active, l.control}
		l.mutex.Unlock()
		for _, j := range jobs {
			if j != nil {
				if err := l.collectOne(j); err != nil {
					return err
				}
			}
		}
	}
}
func (l *lane) collectOne(j *job) error {
	prefix := filepath.Join(l.directory, j.id)
	if j.journal != nil {
		event, e := readObject(prefix+".lifecycle.json", 4096)
		if e == nil && event["id"] == j.id {
			j.journal.observe(j.id, event)
		} else if e != nil && !errors.Is(e, os.ErrNotExist) && !errors.Is(e, windows.ERROR_SHARING_VIOLATION) {
			return e
		}
	}
	body, err := readObject(prefix+".response.json", 32<<20)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return nil
	}
	if err != nil {
		return err
	}
	if body["id"] != j.id {
		return errors.New("file response id mismatch")
	}
	if _, ok := body["success"].(bool); !ok {
		return errors.New("invalid file response")
	}
	if !l.finish(body, "") {
		return errors.New("unexpected file response")
	}
	// Clear the receipt last so a crash cannot make pending work look completed.
	for _, suffix := range []string{".running", ".request.json", ".lifecycle.json", ".fence.json", ".response.json"} {
		err = removeFile(prefix + suffix)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
