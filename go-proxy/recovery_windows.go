package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

// A handle sharing only READ is mutually exclusive with the 1C FileStream.
// Hold it across publishing the next current.json. Old work is never replayed.
func recoverSession(dir, sid string, current object, j *journal) (windows.Handle, error) {
	prev := filepath.Join(dir, sid)
	pending, err := filepath.Glob(filepath.Join(prev, "*.request.json"))
	if err != nil {
		return 0, err
	}
	hasRequest := len(pending) != 0
	running, err := filepath.Glob(filepath.Join(prev, "*.running"))
	if err != nil {
		return 0, err
	}
	pending = append(pending, running...)
	if len(pending) == 0 {
		return 0, nil
	}
	if len(pending) > 1000 {
		return 0, errors.New("recovery_budget_exceeded")
	}
	for _, path := range pending {
		id, _, _ := strings.Cut(filepath.Base(path), ".")
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.String() != id {
			return 0, errors.New("invalid_command_identity")
		}
		marker, err := readObject(filepath.Join(prev, id+".fence.json"), 4096)
		if err != nil {
			return 0, errors.New("legacy_unfenced_request")
		}
		if !reflect.DeepEqual(marker, object{"version": json.Number("1"), "channel": filepath.Base(dir), "session": sid, "id": id}) {
			return 0, errors.New("invalid_executor_fence")
		}
		var state string
		err = j.db.QueryRow("SELECT state FROM operations WHERE id=? AND channel=?", id, filepath.Base(dir)).Scan(&state)
		if err != nil {
			return 0, errors.New("operation_not_recovered")
		}
		switch state {
		case "unknown", "succeeded", "failed", "rejected", "result_expired":
		default:
			return 0, errors.New("operation_not_recovered")
		}
	}
	// Only .request.json is executable. A claimed .running file can finish
	// under the original pointer while the proxy waits for executor.lock.
	if hasRequest {
		if err = removeFile(filepath.Join(prev, "session.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
	}
	path, err := windows.UTF16PtrFromString(filepath.Join(dir, "executor.lock"))
	if err != nil {
		return 0, err
	}
	fence, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return 0, fmt.Errorf("executor fence: %w", err)
	}
	archive := filepath.Join(prev, "retired-current.json")
	if _, err = os.Stat(archive); errors.Is(err, os.ErrNotExist) {
		err = publish(archive, current)
	}
	if err != nil {
		windows.CloseHandle(fence)
		return 0, err
	}
	return fence, nil
}

func (l *lane) serveFiles(ctx context.Context, root string, j *journal) {
	var previous string
	for ctx.Err() == nil {
		l.mutex.Lock()
		err := l.startSession(root, j)
		l.blocked = err != nil
		l.available.Store(err == nil)
		l.mutex.Unlock()
		if err == nil {
			// A collector failure can have an ambiguous physical outcome.
			// Stop this lane until the next process rechecks the journal and fence.
			defer removeFile(filepath.Join(l.directory, "session.json"))
			if err = l.collect(ctx); err != nil {
				l.block()
				log.Printf("channel %s: %v", l.name, err)
			}
			return
		}
		if previous != err.Error() {
			log.Printf("channel %s: %v", l.name, err)
			previous = err.Error()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}
