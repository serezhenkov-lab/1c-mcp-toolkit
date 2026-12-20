package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// Experiment for TASK-041, deliberately test-only. Converting a client UTC
// reading to a proxy time interval requires a proven bound on future drift.
// A successful clock probe alone is not permission to switch protocols.
func trialStart(client, expires time.Time, offset object, drift time.Duration) string {
	if offset["state"] != "ok" && offset["state"] != "skew" || drift < 0 {
		return "unconfirmed"
	}
	earliest := client.Add(-time.Duration(offset["max_ms"].(float64)*float64(time.Millisecond)) - drift)
	latest := client.Add(-time.Duration(offset["min_ms"].(float64)*float64(time.Millisecond)) + drift)
	if !earliest.Before(expires) {
		return "expired"
	}
	if !latest.Before(expires) {
		return "unconfirmed"
	}
	return "start"
}

func TestDeadlineCandidate(t *testing.T) {
	start := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	for _, skew := range []time.Duration{-90 * time.Second, 90 * time.Second} {
		sample := clockRange(clockStamp(start.Add(skew)), start, start.Add(5*time.Millisecond))
		for _, tc := range []struct {
			queue, transfer, approval time.Duration
			want                      string
		}{
			{0, 500, 0, "start"}, {44000, 5000, 10000, "start"}, {45000, 5000, 9950, "unconfirmed"},
			{45000, 5000, 10000, "unconfirmed"}, {30000, 20000, 11000, "expired"},
		} {
			clientNow := start.Add(skew + (tc.queue+tc.transfer+tc.approval)*time.Millisecond)
			if got := trialStart(clientNow, end, sample, 20*time.Millisecond); got != tc.want {
				t.Fatal(skew, tc, got)
			}
		}
		if trialStart(start.Add(skew), end, clockUnknown("clock_jump"), 0) != "unconfirmed" {
			t.Fatal("lost proof")
		}
		if trialStart(end.Add(skew), end, object{"state": "ok", "min_ms": float64(skew.Milliseconds()), "max_ms": float64(skew.Milliseconds())}, 0) != "expired" {
			t.Fatal("exact boundary")
		}
	}
}

func TestDeadlinePreservedThroughDispatch(t *testing.T) {
	l, j := dispatchFixture(t, t.TempDir())
	l.fileChannel = true
	cmd := fileJob("execute_query")
	// Queue time is already consumed by the time the file is staged.
	cmd.deadline = time.Now().Add(17 * time.Second)
	expected := cmd.deadline.UTC().Format("20060102150405")
	if err := l.dispatch(context.Background(), cmd, moveRequest); err != nil {
		t.Fatal(err)
	}
	wire, err := readObject(filepath.Join(l.directory, cmd.id+".request.json"), 4096)
	if err != nil || wire["expires_at"] != expected {
		t.Fatal(wire, err)
	}
	var expires string
	if err = j.db.QueryRow("SELECT expires_at FROM file_dispatch WHERE channel=? AND id=?", l.name, cmd.id).Scan(&expires); err != nil || expires != expected {
		t.Fatal(expires, err)
	}
	// No automatic promotion of a live or mixed channel to a new format.
	for _, k := range []string{"clock", "clock_id", "deadline_mode", "offset_ms"} {
		if _, ok := wire[k]; ok {
			t.Fatal("unexpected negotiation", k)
		}
	}
}
