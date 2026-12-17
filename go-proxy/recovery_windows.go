package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

// A handle sharing only READ is mutually exclusive with the 1C FileStream.
// Hold it across publishing the next current.json. Old work is never replayed.
func recoverSession(dir, sid string, current object, j *journal) (windows.Handle, error) {
	prev := filepath.Join(dir, sid)
	list, err := entries(prev)
	if err != nil {
		return 0, err
	}
	var pending []string
	for _, item := range list {
		name := strings.ToLower(item.Name())
		if strings.HasSuffix(name, ".request.json") {
			return 0, uncertain
		}
		if strings.HasSuffix(name, ".running") {
			pending = append(pending, filepath.Join(prev, item.Name()))
		}
	}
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
		case "succeeded", "failed", "rejected", "result_expired":
		default:
			return 0, errors.New("operation_not_recovered")
		}
	}
	fence, err := exclusive(dir)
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
