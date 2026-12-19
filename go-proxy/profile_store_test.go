package main

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func sampleProfile(t *testing.T, now time.Time) *measurement {
	t.Helper()
	m := measureFixture()
	for i := range m.targets {
		var e dbgsEvent
		raw := strings.Replace(measureEventXML(m, i), "<extId>", "<propertyID>property</propertyID><extensionName>Demo</extensionName><extId>", 1)
		raw = strings.Replace(raw, "<measure>", "<measure><totalIndepServerWorkTime>0.125</totalIndepServerWorkTime>", 1)
		if err := xml.Unmarshal([]byte(raw), &e); err != nil {
			t.Fatal(err)
		}
		m.accept(e)
		if m.targets[i].Independent != 125 {
			t.Fatal("independent server seconds", m.targets[i])
		}
	}
	m.settled = true
	m.meta = profileMeta{ID: m.id, Started: now.Add(-time.Minute), Finished: &now, Reason: "manual", Scenario: "demo", Base: "test", Collection: "quiet_interval"}
	return m
}

func TestProfileRetentionRecoveryIsolation(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Millisecond)
	clock := func() time.Time { return now }
	p, err := openProfiles(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	normal, pinned, active := sampleProfile(t, now), sampleProfile(t, now), sampleProfile(t, now)
	active.meta.Finished = nil
	active.active = true
	for _, m := range []*measurement{normal, pinned, active} {
		if err := p.save("a", m); err != nil {
			t.Fatal(err)
		}
	}
	yes := true
	if err := p.change("a", pinned.id, &yes); err != nil {
		t.Fatal(err)
	}
	if _, err := p.load("b", normal.id); err == nil {
		t.Fatal("cross channel read")
	}
	if other, err := p.list("b", 0, 25); err != nil || len(other["items"].([]profileMeta)) != 0 {
		t.Fatal("cross channel list", other, err)
	}
	if err := p.change("b", normal.id, nil); err == nil {
		t.Fatal("cross channel delete")
	}
	if err := p.change("b", normal.id, &yes); err == nil {
		t.Fatal("cross channel pin")
	}
	if _, err := p.load("a", active.id); err == nil {
		t.Fatal("active visible")
	}
	if err := p.db.Close(); err != nil {
		t.Fatal(err)
	}
	p, err = openProfiles(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer p.db.Close()
	got, err := p.load("a", active.id)
	if err != nil || got.meta.Reason != "interrupted" || !got.partial() || len(got.rows) != 2 {
		t.Fatal("interrupted", got, err)
	}
	for k := range got.rows {
		if k.Module.ExtensionName != "Demo" || k.Module.Type != "ConfigModule" {
			t.Fatal(k)
		}
	}
	now = now.Add(profileRetention - time.Millisecond)
	if _, err := p.load("a", normal.id); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Millisecond)
	if _, err := p.load("a", normal.id); err == nil {
		t.Fatal("expired readable")
	}
	if err := p.prune(); err != nil {
		t.Fatal(err)
	}
	list, err := p.list("a", 0, 20)
	if err != nil || len(list["items"].([]profileMeta)) != 1 {
		t.Fatal(list, err)
	}
	if m, err := p.load("a", pinned.id); err != nil || !m.meta.Pinned {
		t.Fatal(err)
	}
	if err := p.change("a", pinned.id, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.load("a", pinned.id); err == nil {
		t.Fatal("deleted readable")
	}
}

func TestProfileCompare(t *testing.T) {
	a, b := sampleProfile(t, time.Now()), sampleProfile(t, time.Now())
	for _, r := range a.rows {
		r.Self = 0
	}
	for _, r := range b.rows {
		r.Count = 1
	}
	out, err := compareProfiles(a, b, 0, 1)
	if err != nil || out["matched"] != 2 || out["next_offset"] != 1 {
		t.Fatal(out, err)
	}
	delta := out["rows"].([]profileDelta)[0].Difference
	if delta["count"] != int64(-2) || delta["self_percent"] != nil {
		t.Fatal(delta)
	}
	for k, v := range b.rows {
		delete(b.rows, k)
		k.Module.Version = "v2"
		v.measureKey = k
		b.rows[k] = v
		break
	}
	b.problem = "lost"
	out, err = compareProfiles(a, b, 0, 0)
	if err != nil || out["partial"] != true || out["matched"] != 1 || out["unmatched"] != 2 {
		t.Fatal(out, err)
	}
	b.meta.Base = "different"
	if _, err = compareProfiles(a, b, 0, 0); err == nil {
		t.Fatal("base mismatch")
	}
	b.meta.Base = a.meta.Base
	b.meta.Scenario = ""
	if _, err = compareProfiles(a, b, 0, 0); err == nil {
		t.Fatal("unknown scenario")
	}
}

func TestProfileUnverifiedSource(t *testing.T) {
	a, b := sampleProfile(t, time.Now()), sampleProfile(t, time.Now())
	for _, m := range []*measurement{a, b} {
		rows := make(map[measureKey]*measureRow)
		for key, row := range m.rows {
			key.Module.Version = ""
			row.measureKey = key
			rows[key] = row
		}
		m.rows = rows
	}
	out, err := compareProfiles(a, b, 0, 10)
	if err != nil || out["matched"] != 0 || out["unmatched"] != 2 {
		t.Fatal(out, err)
	}
	for _, diff := range out["rows"].([]profileDelta) {
		if diff.Status != "unverified_module" || diff.Difference != nil || diff.Before == nil || diff.After == nil {
			t.Fatal(diff)
		}
	}
	b.targets = b.targets[:1]
	if _, err := compareProfiles(a, b, 0, 10); err == nil {
		t.Fatal("missing target")
	}
}

func TestMeasureLateFragment(t *testing.T) {
	m := measureFixture()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			fmt.Fprintf(w, "<response>%s%s</response>", measureEventXML(m, 0), measureEventXML(m, 1))
		case 2:
			io.WriteString(w, "<response>"+strings.Replace(measureEventXML(m, 0), ">18<", ">19<", 1)+"</response>")
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	s := dbgsSession{measure: m, client: dbgsClient{endpoint: server.URL, http: server.Client()}}
	result, err := s.stopMeasure(t.Context())
	if err != nil || result["total_rows"] != 3 || m.targets[0].Packets != 2 || result["completeness_confirmed"] != false {
		t.Fatal(result, err)
	}
	n := calls.Load()
	if _, err = s.stopMeasure(t.Context()); err != nil || n != calls.Load() {
		t.Fatal("replayed")
	}
	m.accept(dbgsEvent{MeasureStr: "AA=="})
	if !m.partial() {
		t.Fatal("opaque packet ignored")
	}
}

func TestProfileQuota(t *testing.T) {
	dir := t.TempDir()
	ops, err := openJournal(dir + "/operations.sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	defer ops.close()
	p, err := openProfiles(dir, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer p.db.Close()
	if _, err = p.db.Exec("PRAGMA max_page_count=1"); err != nil {
		t.Fatal(err)
	}
	var failed bool
	for i := 0; i < 40; i++ {
		if err = p.save("a", sampleProfile(t, time.Now())); err != nil {
			failed = true
			break
		}
	}
	if !failed {
		t.Fatal("expected storage pressure")
	}
	if err = ops.db.Ping(); err != nil {
		t.Fatal(err)
	}
}

func TestProfilePingBoundary(t *testing.T) {
	const maxPing = 16 << 20
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const xmlBody = "<response/>"
		io.WriteString(w, xmlBody+strings.Repeat(" ", maxPing-len(xmlBody)))
	}))
	defer server.Close()
	s := dbgsSession{client: dbgsClient{endpoint: server.URL, http: server.Client()}}
	if _, err := s.ping(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestProfileRowCap(t *testing.T) {
	m := measureFixture()
	var e dbgsEvent
	if err := xml.Unmarshal([]byte(measureEventXML(m, 0)), &e); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= maxMeasureRows; i++ {
		e.Measure.Modules[0].Lines[0].Number = i
		m.accept(e)
	}
	if m.problem != "" || len(m.rows) != maxMeasureRows {
		t.Fatal(m.problem)
	}
	e.Measure.Modules[0].Lines[0].Number++
	m.accept(e)
	if m.problem == "" || len(m.rows) != maxMeasureRows {
		t.Fatal("row cap")
	}
}
