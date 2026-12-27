package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func clockStamp(x time.Time) int64 { return x.UnixMilli() - time.Time{}.UnixMilli() }

func TestClockIntervals(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	q := clockChallenge{"challenge", t0, true}
	for _, tc := range []struct {
		out, back time.Duration
		offset    int
		state     string
	}{
		{10, 20, -30, "skew"}, {10, 20, 90, "skew"}, {10, 20, 0, "ok"}, {0, 0, 10, "uncertain"}, {0, 0, -10, "uncertain"},
		{1, 9000, 15, "uncertain"}, {9000, 1, -15, "uncertain"},
	} {
		duration := (tc.out + tc.back) * time.Millisecond
		stamp := clockStamp(t0.Add(tc.out*time.Millisecond + time.Duration(tc.offset)*time.Second))
		s := q.measure(clockReply{Client: stamp, Server: stamp}, t0.Add(duration), duration)
		for _, side := range []object{s.client, s.server} {
			target := float64(tc.offset * 1000)
			if side["state"] != tc.state || side["min_ms"].(float64) > target || side["max_ms"].(float64) < target ||
				side["uncertainty_ms"].(float64) != (float64(tc.out+tc.back)+101)/2 {
				t.Fatal(tc, side)
			}
		}
	}
	for _, delay := range []time.Duration{11*time.Second + 10*time.Millisecond, presenceTTL} {
		sample := q.measure(clockReply{Client: clockStamp(t0)}, t0.Add(delay), delay)
		if delay < presenceTTL && sample.client["state"] != "uncertain" || delay == presenceTTL && sample.client["reason"] != "probe_timeout" {
			t.Fatal(sample)
		}
	}
	for _, jump := range []time.Duration{-time.Minute, time.Minute} {
		sample := q.measure(clockReply{}, t0.Add(jump), time.Second)
		if sample.client["reason"] != "clock_jump" || sample.server["reason"] != "clock_jump" {
			t.Fatal(sample)
		}
	}
}

func TestClockReplay(t *testing.T) {
	start := time.Now()
	q := clockChallenge{uuid.NewString(), start, true}
	f := formObservation{formSignal: formSignal{Session: uuid.NewString(), Capabilities: []string{"clock_probe"}, State: "idle"}, seen: start}
	send := func(id, session string, server int64, when time.Time) clockSample {
		f.Clock, _ = json.Marshal(clockReply{ID: id, Session: session, Client: clockStamp(start.Add(-30 * time.Second)), Server: server})
		return q.accept(f.formSignal, f.measurement, when)
	}
	f.measurement = send(q.id, f.Session, clockStamp(start.Add(90*time.Second)), start.Add(time.Second))
	if f.measurement.client["max_ms"].(float64) >= 0 || f.measurement.server["min_ms"].(float64) <= 0 {
		t.Fatal(f.measurement)
	}
	if repeat := send(q.id, f.Session, 0, start.Add(2*time.Second)); repeat.server["state"] != "skew" || repeat.duration != time.Second {
		t.Fatal("renewed by echo")
	}
	if f.clockStatus(start.Add(presenceTTL))["server"].(object)["reason"] != "stale" {
		t.Fatal("stale form")
	}
	f.seen = start.Add(clockTTL)
	if f.clockStatus(f.measurement.received.Add(clockTTL))["client"].(object)["reason"] != "stale" {
		t.Fatal("stale sample")
	}
	old := q.id
	q.id = uuid.NewString()
	if !send(old, f.Session, 0, start).received.IsZero() || !send(q.id, uuid.NewString(), 0, start).received.IsZero() {
		t.Fatal("replayed clock")
	}
	f.Clock = nil
	if !q.accept(f.formSignal, f.measurement, start).received.IsZero() {
		t.Fatal("reused old answer")
	}
	partial := send(q.id, f.Session, 0, start.Add(time.Second))
	if partial.server["reason"] != "missing_stamp" || partial.client["state"] != "skew" {
		t.Fatal(partial)
	}
	jump := send(q.id, f.Session, clockStamp(start), start.Add(time.Second))
	if jump.server["reason"] != "clock_jump" || jump.client["state"] != "skew" {
		t.Fatal(jump)
	}
	f.Clock, _ = json.Marshal(object{"id": q.id, "session": f.Session, "client": "bad", "server": clockStamp(start.Add(90 * time.Second))})
	corrupt := q.accept(f.formSignal, f.measurement, start.Add(time.Second))
	if corrupt.client["reason"] != "missing_stamp" || corrupt.server["state"] != "skew" {
		t.Fatal(corrupt)
	}
}

func TestClockFileProbe(t *testing.T) {
	l, _ := dispatchFixture(t, t.TempDir())
	l.fileChannel = true
	dir := l.directory
	folder := filepath.Join(filepath.Dir(dir), "presence")
	var r presenceReader
	now := time.Now()
	r.scan(dir, l.name, now)
	challenge, err := readObject(filepath.Join(folder, "probe.json"), 4096)
	if err != nil || challenge["measure_clock"] != true || !canonical(r.clock.id) {
		t.Fatal(challenge, err)
	}
	id := uuid.NewString()
	body := object{"instance": id, "version": 1, "seq": 1, "state": "idle", "session": r.session, "channel": l.name, "build": "26.D20.U19", "probe": r.probe, "capabilities": []string{"clock_probe"}, "clock": object{"id": challenge["clock_id"], "session": r.session, "client": clockStamp(now)}}
	if err = publish(filepath.Join(folder, id+".json"), body); err != nil {
		t.Fatal(err)
	}
	r.scan(dir, l.name, time.Now())
	l.presence = r.presenceSnapshot
	status := l.channelStatus()
	if status["session_count"] != 1 {
		t.Fatal(status)
	}
	obs := status["instances"].([]object)[0]["clock"].(object)
	if obs["client"].(object)["state"] != "ok" || obs["server"].(object)["reason"] != "missing_stamp" || l.active != nil || status["readiness"] != "unknown" {
		t.Fatal(status)
	}
	r.scan(dir, l.name, now.Add(probeInterval))
	if r.clock.scheduled {
		t.Fatal("unnecessary server call")
	}
	r.scan(dir, l.name, now.Add(clockInterval))
	if !r.clock.scheduled {
		t.Fatal("missing probe")
	}
	l.directory = filepath.Join(filepath.Dir(dir), uuid.NewString())
	if len(l.channelStatus()["instances"].([]object)) != 0 {
		t.Fatal("clock leaked across generations")
	}
}

func TestClockCompactSignal(t *testing.T) {
	l, _ := dispatchFixture(t, t.TempDir())
	dir := l.directory
	id, attempt := uuid.NewString(), uuid.NewString()
	path := filepath.Join(filepath.Dir(dir), "presence", id+".json.ready")
	var r presenceReader
	send := func(seq int, ref string) formObservation {
		t.Helper()
		r.scanWithClock(dir, l.name, time.Now(), true)
		stamp := clockStamp(time.Now())
		body := object{"version": 1, "channel": l.name, "instance": id, "session": r.session,
			"seq": seq, "state": "idle", "probe": r.probe,
			"clock": object{"id": r.clock.id, "session": r.session, "client": stamp, "server": stamp}}
		if ref == "" {
			body["build"], body["capabilities"] = "26.D23.K50", []string{"clock_probe"}
			body["connection"] = object{"form_attempt": attempt}
		} else {
			body["details_ref"] = ref
		}
		if err := publish(path, body); err != nil {
			t.Fatal(err)
		}
		r.scan(dir, l.name, time.Now())
		f := r.forms[id]
		if f.Seq != uint64(seq) {
			t.Fatal("signal not read", seq)
		}
		return f
	}
	first := send(1, "")
	if first.measurement.id != r.clock.id {
		t.Fatal("full signal did not establish clock support")
	}
	next := send(2, attempt)
	if next.measurement.id == first.measurement.id || next.measurement.id != r.clock.id ||
		next.measurement.client["state"] != "ok" || next.measurement.server["state"] != "ok" {
		t.Fatal("compact signal lost the new clock sample")
	}
	if other := send(3, uuid.NewString()); other.measurement.id != "" || len(other.Capabilities) != 0 {
		t.Fatal("a different form attempt inherited clock support")
	}
}

func TestRegistrationProbeUsesClientClock(t *testing.T) {
	before := time.Now()
	reg := testRegistry(t, t.TempDir(), nil)
	probe, err := readObject(filepath.Join(reg.folder, "probe.json"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := probe["published_ms"].(json.Number).Int64()
	if err != nil || stamp < clockStamp(before) || stamp > clockStamp(time.Now()) {
		t.Fatalf("invalid 1C time %d: %v", stamp, err)
	}
}
