package main

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
)

const measureObject = "799528fe-9577-4418-bf04-2742a8c54cdb"

func measureFixture() *measurement {
	m := &measurement{id: uuid.NewString(), rows: map[measureKey]*measureRow{}}
	session, base := uuid.NewString(), uuid.NewString()
	for _, kind := range []string{"ManagedClient", "ServerEmulation"} {
		m.targets = append(m.targets, measuredTarget{dbgsTarget: dbgsTarget{ID: uuid.NewString(), Number: 7, SessionID: session, BaseID: base, Type: kind}})
	}
	return m
}

func measureEventXML(m *measurement, i int) string {
	t := m.targets[i]
	target := fmt.Sprintf(`<targetID><id>%s</id><seanceId>%s</seanceId><seanceNo>7</seanceNo><infoBaseInstanceID>%s</infoBaseInstanceID><targetType>%s</targetType></targetID>`, t.ID, t.SessionID, t.BaseID, t.Type)
	return `<result xmlns:d="urn:measure"><cmdID>measureResultProcessing</cmdID>` + target + `<measure>` + target +
		`<d:performanceFrequency>10000000</d:performanceFrequency><d:totalDurability>22000</d:totalDurability>
 <d:moduleData><d:moduleID><objectID>` + measureObject + `</objectID><extId>3</extId><version>abc</version></d:moduleID>
 <d:lineInfo><d:lineNo>18</d:lineNo><d:frequency>3</d:frequency><d:durability>20000</d:durability>
 <d:pureDurability>5000</d:pureDurability><d:serverCallSignal>1</d:serverCallSignal></d:lineInfo></d:moduleData>
 <d:sessionID>` + m.id + `</d:sessionID></measure></result>`
}

func TestMeasureIdentityAndClocks(t *testing.T) {
	m := measureFixture()
	var e dbgsEvent
	if err := xml.Unmarshal([]byte(measureEventXML(m, 0)), &e); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*measurePacket){
		func(p *measurePacket) { p.ID = uuid.NewString() },
		func(p *measurePacket) { p.Target.ID = uuid.NewString() },
		func(p *measurePacket) { p.Target.SessionID = uuid.NewString() },
		func(p *measurePacket) { p.Target.BaseID = uuid.NewString() },
	} {
		p := *e.Measure
		mutate(&p)
		wrong := e
		wrong.Measure = &p
		m.accept(wrong)
	}
	if len(m.rows) != 0 {
		t.Fatal("accepted unrelated measurements")
	}
	m.accept(e)
	m.accept(e)
	page, err := m.page(measureQuery{Object: measureObject, Calls: true})
	if err != nil || page["partial"] != true || page["total_rows"] != 1 {
		t.Fatal(page, err)
	}
	r := page["rows"].([]*measureRow)[0]
	if r.Count != 6 || r.Total != 4 || r.Self != 1 || r.TotalTicks != 40000 || r.SelfTicks != 10000 || r.Module.Extension != "3" || r.Module.Version != "abc" {
		t.Fatal(r)
	}
	e.Measure.Hz = 5000000
	m.accept(e)
	if r.Total != 8 || r.Hz != 0 || r.TotalTicks != 0 {
		t.Fatal(r)
	}
	e.Measure.Modules[0].ID.Version = "changed"
	m.accept(e)
	if len(m.rows) != 2 {
		t.Fatal("merged versions")
	}
	e.Measure.Hz = 0
	m.accept(e)
	if m.problem == "" {
		t.Fatal("accepted zero clock")
	}
}

func TestMeasureStopDelayedAndPartial(t *testing.T) {
	for _, mode := range []string{"combined", "delayed", "retry", "oversize", "large"} {
		t.Run(mode, func(t *testing.T) {
			m := measureFixture()
			m.active = true
			var stops, pings atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("cmd") {
				case "setMeasureMode":
					stops.Add(1)
					data, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(data), "<measureModeSeanceID>"+uuid.Nil.String()+"</measureModeSeanceID>") {
						t.Error("wrong stop request")
					}
				case "pingDebugUIParams":
					n := pings.Add(1)
					if n > 1 && mode == "combined" || n > 2 && (mode == "delayed" || mode == "large") || n > 3 {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					if n == 2 && mode == "retry" {
						http.Error(w, "lost", 503)
						return
					}
					if mode == "oversize" && n == 2 {
						io.WriteString(w, strings.Repeat(" ", dbgsMaxPing+1))
						return
					}
					io.WriteString(w, "<response>")
					if mode == "large" {
						io.WriteString(w, strings.Repeat(" ", dbgsMaxResponse+1))
					}
					if n == 1 {
						io.WriteString(w, measureEventXML(m, 0))
					}
					if mode == "combined" || n > 1 {
						io.WriteString(w, measureEventXML(m, 1))
					}
					io.WriteString(w, "</response>")
				default:
					t.Error("unexpected command")
				}
			}))
			defer server.Close()
			s := dbgsSession{measure: m, client: dbgsClient{endpoint: server.URL, http: server.Client()}}
			got, err := s.stopMeasure(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if mode == "retry" || mode == "oversize" {
				if got["partial"] != true || got["warning"] == nil || got["total_rows"] != 1 {
					t.Fatal(got)
				}
				got, err = s.stopMeasure(t.Context())
			}
			if err != nil || got["partial"] != (mode == "oversize") || got["total_rows"] != 2 || stops.Load() != 1 {
				t.Fatal(got, err)
			}
			for _, target := range m.targets {
				if target.Packets != 1 {
					t.Fatal(target)
				}
			}
		})
	}
}

func TestMeasureOwnerAndPaging(t *testing.T) {
	m := measureFixture()
	d := localDebugger{owner: "alice", session: &dbgsSession{target: m.targets[0].dbgsTarget, measure: m}}
	for _, name := range []string{"debug_measure_stop", "debug_measure_results", "debug_measure_clear", "debug_measure_start"} {
		if _, err := d.callMeasure(t.Context(), "bob", 7, name, nil); err == nil {
			t.Fatal("wrong owner", name)
		}
		if _, err := d.callMeasure(t.Context(), "alice", 8, name, nil); err == nil {
			t.Fatal("wrong session", name)
		}
		args := json.RawMessage(`{"measurement_id":"` + uuid.NewString() + `"}`)
		if _, err := d.callMeasure(t.Context(), "alice", 7, name, args); err == nil {
			t.Fatal("stale request", name)
		}
	}
	for i := 1; i <= 3; i++ {
		k := measureKey{Line: i, Module: measureModule{dbgsModule: dbgsModule{ObjectID: measureObject}}}
		m.rows[k] = &measureRow{measureKey: k, Self: float64(i), Total: float64(4 - i)}
	}
	for _, tc := range []struct {
		sort string
		want int
	}{{"", 3}, {"line", 1}, {"total_ms", 1}, {"count", 1}} {
		p, err := m.page(measureQuery{Sort: tc.sort, Limit: 1})
		if err != nil || p["next_offset"] != 1 || p["rows"].([]*measureRow)[0].Line != tc.want {
			t.Fatal(p, err)
		}
	}
	if p, _ := m.page(measureQuery{Exclude: measureObject}); p["total_rows"] != 0 {
		t.Fatal(p)
	}
	for _, q := range []measureQuery{{Limit: 201}, {Offset: -1}, {Sort: "invalid"}, {Object: "invalid"}} {
		if _, err := m.page(q); err == nil {
			t.Fatal(q)
		}
	}
	m.accept(dbgsEvent{Kind: "targetQuit", Target: m.targets[0].dbgsTarget})
	if m.problem == "" {
		t.Fatal("missed target exit")
	}
}

func TestMeasureClusterAndRollback(t *testing.T) {
	for _, failStart := range []bool{false, true} {
		t.Run(fmt.Sprintf("failStart=%v", failStart), func(t *testing.T) {
			m := measureFixture()
			client, server := m.targets[0].dbgsTarget, m.targets[1].dbgsTarget
			server.Type = "Server"
			var starts, stops, attach, release atomic.Int32
			dbgs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				switch r.URL.Query().Get("cmd") {
				case "getDbgAllTargetStates":
					io.WriteString(w, "<response>")
					for _, target := range []dbgsTarget{client, server} {
						fmt.Fprintf(w, "<item><targetID><id>%s</id><targetType>%s</targetType><seanceNo>7</seanceNo><infoBaseAlias>TestBase</infoBaseAlias><seanceId>%s</seanceId><infoBaseInstanceID>%s</infoBaseInstanceID></targetID></item>", target.ID, target.Type, target.SessionID, target.BaseID)
					}
					io.WriteString(w, "</response>")
				case "attachDetachDbgTargets":
					if !strings.Contains(string(data), server.ID) {
						t.Error("wrong target")
					}
					if strings.Contains(string(data), "<attach>true</attach>") {
						attach.Add(1)
					} else {
						release.Add(1)
					}
				case "setMeasureMode":
					if strings.Contains(string(data), uuid.Nil.String()) {
						stops.Add(1)
					} else {
						starts.Add(1)
						if failStart {
							http.Error(w, "lost response", 503)
						}
					}
				case "setBreakpoints", "detachDebugUI":
				default:
					t.Error("unexpected command")
				}
			}))
			defer dbgs.Close()
			s := &dbgsSession{target: client, client: dbgsClient{http: dbgs.Client(), endpoint: dbgs.URL, clusterServer: true, alias: "TestBase"}}
			_, err := s.startMeasure(t.Context(), true)
			if failStart {
				if err == nil || s.measure != nil || release.Load() != 1 {
					t.Fatal("missing rollback", err)
				}
			} else {
				if err != nil || s.measure.targets[1].Type != "Server" {
					t.Fatal(err)
				}
				d := localDebugger{session: s}
				if _, err := d.detach(t.Context(), nil, struct{}{}); err != nil || d.session != nil {
					t.Fatal("detach", err)
				}
			}
			if starts.Load() != 1 || stops.Load() != 1 || attach.Load() != 1 {
				t.Fatal("unexpected number of control commands")
			}
		})
	}
}
