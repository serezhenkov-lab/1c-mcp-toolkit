package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestProfileRecoverDeadlineWhileTimerWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := measureFixture()
		m.active = true
		m.meta = profileMeta{ID: m.id, Deadline: time.Now().Add(time.Second)}
		extra := &mcp.RequestExtra{Header: http.Header{profileKeyHeader: {strings.Repeat("k", 32)}}}
		d := localDebugger{
			owner: "original", profileChannel: "test", profiles: &profileStore{},
			session:  &dbgsSession{target: m.targets[0].dbgsTarget, measure: m},
			recovery: profileKey(extra),
		}
		raw := json.RawMessage(`{"measurement_id":"` + m.id + `"}`)
		reclaim := func(owner string) (any, error) {
			return d.callBound(t.Context(), owner, d.session.target.Number, d.profileChannel, "debug_measure_recover", raw, extra)
		}

		// Keep the timer from finalizing the measurement until recovery returns.
		d.mu.Lock()
		defer func() {
			d.cancelTimer()
			d.session = nil
			d.mu.Unlock()
		}()
		d.schedule(m)
		if _, err := reclaim("current"); err != nil || d.owner != "current" {
			t.Fatalf("recovery before deadline: owner=%q err=%v", d.owner, err)
		}
		time.Sleep(time.Until(m.meta.Deadline))
		if got, err := reclaim("late"); err == nil || got != nil || d.owner != "current" {
			t.Fatalf("recovery at deadline: owner=%q result=%v err=%v", d.owner, got, err)
		}
	})
}
