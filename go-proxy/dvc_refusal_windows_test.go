package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestDVCRefusalTable(t *testing.T) {
	reg, h := openUnifiedStand(t, t.TempDir())
	m := testHello()
	w := localDVC(t, h)
	readyDVC(t, h, w, boundDVC(t, h, w, m, nil))
	wantDB := strings.Repeat("b", 64)
	for _, tc := range []struct {
		want, wire string
		change     func(*dvcHello)
	}{
		{"channel_busy", "channel_busy", func(*dvcHello) {}},
		{"database_mismatch", "access_denied", func(in *dvcHello) { in.DB = wantDB }},
		{"peer_mismatch", "access_denied", func(in *dvcHello) { in.Principal = uuid.NewString() }},
		{"peer_mismatch", "access_denied", func(in *dvcHello) { in.Binding = uuid.NewString() }},
		{"protocol_error", "access_denied", func(in *dvcHello) { in.Principal = "invalid" }},
		{"missing_capability", "missing_capability", func(in *dvcHello) { in.Required = []string{"future"} }},
		{"unknown", "", nil},
	} {
		t.Run(tc.want, func(t *testing.T) {
			in := m
			in.Attempt = uuid.NewString()
			if tc.change != nil {
				tc.change(&in)
				peer := localDVC(t, h)
				sendDVC(t, peer, dHello, in)
				if out := receiveDVC(t, peer, dError); len(out) != 1 || out["code"] != tc.wire {
					t.Fatal(out)
				}
			} else {
				h.rejectHello(in, "unmapped_failure")
			}
			row := object{"name": m.Channel}
			h.describeRefusals([]object{row}, time.Now())
			v, ok := row["dvc_refusal"].(object)
			if !ok || v["reason"] != tc.want || v["hint"] == "" || v["attempt"] != in.Attempt[:8] || v["stage"] == "" || v["at"] == nil {
				t.Fatal(row)
			}
			raw, _ := json.Marshal(v)
			for _, secret := range []string{m.DB, in.DB, in.Principal, in.Attempt, in.Binding, h.proxy, "unmapped_failure"} {
				if strings.Contains(string(raw), secret) {
					t.Fatal("sensitive or unchecked field in response")
				}
			}
		})
	}
	if h.offlineRefusal(m.Channel, time.Now().Add(refusalTTL)) {
		t.Fatal("expired")
	}
	alt := testHello()
	alt.DB = wantDB
	alt.Channel = "alternative"
	if _, why := reg.bind(alt.Channel, alt.DB, alt.Instance, alt.Attempt, true, time.Now()); why != "" {
		t.Fatal(why)
	}
	b := testHello()
	b.Channel = "file"
	if _, why := reg.bind(b.Channel, b.DB, b.Instance, b.Attempt, true, time.Now()); why != "" {
		t.Fatal(why)
	}
	b.DB = "v2:bsp:" + wantDB + ":" + b.DB
	for _, tag := range []pluginTag{{}, {1}} {
		if h.attach(b, &dvcSession{plugin: tag}) != "access_denied" {
			t.Fatal("file conflict")
		}
		row := object{"name": b.Channel}
		h.describeRefusals([]object{row}, time.Now())
		v := row["dvc_refusal"].(object)
		if v["reason"] != "database_mismatch" || v["transport"] != "file" || v["possible_bsp"] != true || v["previous"] == v["requested"] {
			t.Fatal(v)
		}
		if names, ok := v["alternatives"].([]string); ok != (tag != (pluginTag{})) || ok && (len(names) != 1 || names[0] != alt.Channel) {
			t.Fatal(v)
		}
	}
	only := map[string]channelInfo{b.Channel: {Connection: "file"}}
	reg.monitor.history.extra.Store(&only)
	row := object{"name": b.Channel}
	h.describeRefusals([]object{row}, time.Now())
	if row["dvc_refusal"].(object)["alternatives"] != nil {
		t.Fatal("hidden route disclosed")
	}
}
