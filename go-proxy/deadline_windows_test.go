package main

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"
)

// Experiment for TASK-041, deliberately test-only. Converting a client UTC
// reading to a proxy time interval requires a proven bound on future drift.
// A successful clock probe alone is not permission to switch protocols.
// A diagnostic warning boundary is unrelated to the command's expiry.
func trialBounds(offset object) (time.Duration, time.Duration, bool) {
	switch offset["state"] {
	case "ok", "skew":
	case "uncertain":
		if offset["reason"] != "threshold_overlap" {
			return 0, 0, false
		}
	default:
		return 0, 0, false
	}
	lo, a := offset["min_ms"].(float64)
	hi, b := offset["max_ms"].(float64)
	const limit = float64(365 * 24 * time.Hour / time.Millisecond)
	if !a || !b || !(lo >= -limit && lo <= hi && hi <= limit) {
		return 0, 0, false
	}
	return time.Duration(math.Floor(lo * 1e6)), time.Duration(math.Ceil(hi * 1e6)), true
}

func trialStart(client, expires time.Time, offset object, drift time.Duration) string {
	lo, hi, ok := trialBounds(offset)
	if !ok || drift < 0 || expires.IsZero() || client.IsZero() {
		return "unconfirmed"
	}
	earliest := client.Add(-hi).Add(-drift)
	latest := client.Add(-lo).Add(drift)
	if !earliest.Before(expires) {
		return "expired"
	}
	if !latest.Before(expires) {
		return "unconfirmed"
	}
	return "start"
}

// Trial only. A preflight poll can wait for a newer scheduled sample, but
// cannot move the original expiry or substitute another executor.
type trialDeadline struct {
	expires           time.Time
	session, instance string
}

func (d trialDeadline) check(now, client time.Time, f formObservation, drift time.Duration, preflight bool) string {
	if d.expires.IsZero() || d.session == "" || d.instance == "" || f.Session != d.session || f.Instance != d.instance || !f.fresh(now) || now.Before(f.seen) {
		return "unconfirmed"
	}
	if preflight && !now.Before(d.expires) {
		return "expired"
	}
	status := f.clockStatus(now)
	offset := status["client"].(object)
	if preflight {
		if offset["reason"] == "no_response" || offset["reason"] == "stale" {
			return "wait"
		}
		if _, _, ok := trialBounds(offset); !ok || drift < 0 {
			return "unconfirmed"
		}
		if now.Sub(f.measurement.received) >= clockInterval/2 {
			return "wait"
		}
		return "ready"
	}
	return trialStart(client, d.expires, offset, drift)
}

func TestDeadlinePreflight(t *testing.T) {
	now := time.Now()
	d := trialDeadline{now.Add(time.Minute), "generation", "form"}
	f := formObservation{formSignal: formSignal{Session: d.session, Instance: d.instance, Capabilities: []string{"clock_probe"}}, seen: now}
	check := func(want string, elapsed time.Duration, preflight bool) {
		t.Helper()
		at := now.Add(elapsed)
		f.seen = at
		if got := d.check(at, at, f, 0, preflight); got != want {
			t.Fatalf("elapsed %v preflight %v: got %s, want %s", elapsed, preflight, got, want)
		}
	}
	check("wait", 0, true)
	check("unconfirmed", 0, false)
	f.measurement = clockSample{received: now, client: object{"state": "ok", "min_ms": 0., "max_ms": 100.}}
	check("ready", 29*time.Second, true)
	check("wait", 30*time.Second, true)
	f.measurement.received = now.Add(50 * time.Second)
	check("ready", 51*time.Second, true)
	check("start", 59*time.Second, false)
	check("expired", 60*time.Second, true)
	check("unconfirmed", 60*time.Second, false)
	check("expired", 61*time.Second, false)
	check("unconfirmed", 170*time.Second, false)
	f.Instance = "other"
	check("unconfirmed", 52*time.Second, true)
	f.Instance = d.instance
	f.Session = "other"
	check("unconfirmed", 52*time.Second, false)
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

// TASK-041, RDP series 2026-12-21, rdp-clock-2026-12-21.csv.
// Replay measured intervals against a synthetic 60s deadline. Zero drift
// is an optimistic test assumption, not a bound for the live transport.
func TestDeadlineObservedRDPIntervals(t *testing.T) {
	end := time.Date(2026, 12, 21, 6, 45, 0, 0, time.UTC)
	a := object{"state": "uncertain", "reason": "threshold_overlap", "min_ms": 1141.1546, "max_ms": 10244.661}
	b := object{"state": "ok", "min_ms": 1782.5934, "max_ms": 8885.3588}
	for _, tc := range []struct {
		offset         object
		clientRelative time.Duration
		want           string
	}{
		{clockUnknown("no_response"), -30 * time.Second, "unconfirmed"},
		{a, -30 * time.Second, "start"},
		{a, 2 * time.Second, "unconfirmed"},
		{a, 11 * time.Second, "expired"},
		{object{"state": "uncertain", "reason": "clock_jump", "min_ms": 0., "max_ms": 1.}, -30 * time.Second, "unconfirmed"},
		{object{"state": "ok", "min_ms": 1., "max_ms": 0.}, -30 * time.Second, "unconfirmed"},
		{object{"state": "ok", "min_ms": math.NaN(), "max_ms": 1.}, -30 * time.Second, "unconfirmed"},
		{object{"state": "ok"}, -30 * time.Second, "unconfirmed"},
		{b, -30 * time.Second, "start"},
		{b, 1782 * time.Millisecond, "start"},
		{b, 1783 * time.Millisecond, "unconfirmed"},
		{b, 8885 * time.Millisecond, "unconfirmed"},
		{b, 8886 * time.Millisecond, "expired"},
	} {
		if got := trialStart(end.Add(tc.clientRelative), end, tc.offset, 0); got != tc.want {
			t.Fatalf("client relative to expiry %v, offset %v: got %s, want %s", tc.clientRelative, tc.offset, got, tc.want)
		}
	}
}

// Replay trial-preflight-2026-12-21.csv using the latest possible client
// reading at the observed busy signal. Neither busy nor the assumed 20ms
// drift is proof of the real entry time or a production drift bound.
func TestDeadlineRDPPreflightReplay(t *testing.T) {
	const drift = 20 * time.Millisecond
	start := time.Now()
	d := trialDeadline{start.Add(time.Minute), "session", "form"}
	for _, tc := range []struct {
		value                         int
		waitMS, ageMS, busyMS, lo, hi float64
	}{
		{4201, 13369.840, 141.393, 23105.8267, 1445.6071, 6547.5001},
		{4202, 21.627, 20966.4035, 13230.3351, 1445.6071, 6547.5001},
		{4203, 13341.405, 673.3866, 21985.6373, 1096.0179, 10201.7292},
		{4211, 27702.258, 443.8802, 37458.5104, 1493.7207, 14596.3079},
		{4212, 31.121, 21262.5833, 9907.0171, 1493.7207, 14596.3079},
		{4213, 16482.668, 507.372, 24866.6325, 1061.7296, 8164.8286},
	} {
		offset := object{"state": "ok", "min_ms": tc.lo, "max_ms": tc.hi}
		if tc.hi > float64(clockLimit.Milliseconds()) {
			offset["state"], offset["reason"] = "uncertain", "threshold_overlap"
		}
		at := start.Add(time.Duration(tc.waitMS * 1e6))
		f := formObservation{formSignal: formSignal{Session: d.session, Instance: d.instance, Capabilities: []string{"clock_probe"}}, seen: at}
		f.measurement = clockSample{client: offset, received: at.Add(-time.Duration(tc.ageMS * 1e6))}
		if got := d.check(at, time.Time{}, f, drift, true); got != "ready" {
			t.Fatal(tc.value, got)
		}
		f.seen = start.Add(time.Duration(tc.busyMS * 1e6))
		client := f.seen.Add(time.Duration(math.Ceil(tc.hi*1e6)) + drift)
		if got := d.check(f.seen, client, f, drift, false); got != "start" {
			t.Fatal(tc.value, got)
		}
		// Waiting for approval must consume the same absolute budget.
		want := "start"
		if tc.value == 4211 {
			want = "unconfirmed"
		}
		if got := d.check(f.seen.Add(10*time.Second), client.Add(10*time.Second), f, drift, false); got != want {
			t.Fatal(tc.value, got)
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
