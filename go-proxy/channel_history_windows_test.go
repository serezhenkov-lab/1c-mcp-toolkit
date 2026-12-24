package main

import (
	"github.com/google/uuid"
	"net/url"
	"testing"
	"time"
)

func TestLinkedChannelHistory(t *testing.T) {
	reg, h := openUnifiedStand(t, t.TempDir())
	history := testHistory(t, reg.monitor.channels)
	reg.monitor.history = history
	m := testHello()
	if _, why := reg.bind(m.Channel, m.DB, m.Instance, m.Attempt, false, time.Now()); why != "" {
		t.Fatal(why)
	}
	start := time.Now()
	local := sampleCall(m.Channel, "success", start, nil)
	for i := range local {
		local[i].sourceKey = m.Channel
	}
	if err := history.write(local[:1]); err != nil {
		t.Fatal(err)
	}
	reg.leave(m.Channel, m.Instance, m.Attempt, reg.receipt(m.Channel, m.Instance, m.Attempt), false)
	m.Attempt = uuid.NewString()
	w := localDVC(t, h)
	gen := boundDVC(t, h, w, m, nil)
	readyDVC(t, h, w, gen)
	scope := reg.monitor.visible()[m.Channel]
	if scope.linkedKey != m.Channel || scope.historyKey == "" {
		t.Fatal(scope)
	}
	remote := sampleCall(m.Channel, "error", start.Add(time.Second), nil)
	for i := range remote {
		remote[i].sourceKey = scope.historyKey
	}
	if err := history.write([]callEvent{local[1], remote[0]}); err != nil {
		t.Fatal(err)
	}
	sendDVC(t, w, dClose, object{"generation": gen})
	receiveDVC(t, w, dClosed)
	if _, why := reg.bind(m.Channel, m.DB, m.Instance, uuid.NewString(), true, time.Now()); why != "" {
		t.Fatal(why)
	}
	if err := history.write([]callEvent{remote[1], remote[1]}); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"channel": {m.Channel}}
	log, status := history.read(t.Context(), "/ui/log", q)
	if status != 200 || log["count"] != 2 {
		t.Fatal(status, log)
	}
	stats, status := history.read(t.Context(), "/ui/stats", q)
	totals := stats["totals"].(totals)
	if status != 200 || totals.Count != 2 || totals.Success != 1 || totals.Errors != 1 {
		t.Fatal(stats)
	}
	if history.last(m.Channel).(object)["ID"] != remote[0].ID {
		t.Fatal("wrong latest")
	}
	onlyLocal := map[string]channelInfo{m.Channel: {Connection: "http"}}
	history.extra.Store(&onlyLocal)
	if _, status := history.read(t.Context(), "/ui/call", url.Values{"id": {remote[0].ID}}); status != 404 {
		t.Fatal("protected history exposed")
	}
}
