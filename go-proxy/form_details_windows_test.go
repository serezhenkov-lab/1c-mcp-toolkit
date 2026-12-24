package main

import (
	"encoding/base64"
	"encoding/json"
	"github.com/google/uuid"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func detailsFixture() object {
	return object{"enabled": true, "platform_version": "8.3.27.2342", "approval_mode": "ask", "details_version": 1,
		"configuration": "Тест, редакция 3.0", "release": "3.0.1.2", "base": "Демо", "share_host": true, "client_host": "TEST-PC",
		"client_ips": []string{"192.0.2.1", "192.0.2.1", "127.0.0.1", "::1", "fe80::1%12", "2001:db8::1", "garbage"},
		"build":      "26.D23.K50", "version": 1, "capabilities": []string{"registration", "connection_diagnostics"}}
}
func TestMonitorHTTPInstances(t *testing.T) {
	l := &lane{}
	l.registration.database = "db"
	now := time.Now()
	a, b, attempt := uuid.NewString(), uuid.NewString(), uuid.NewString()
	raw := detailsFixture()
	send := func(id, attempt string) {
		l.registration.touch(id, attempt, now)
		body, _ := json.Marshal(raw)
		l.connectionHeader(base64.StdEncoding.EncodeToString(body), id, attempt)
	}
	send(a, attempt)
	now = now.Add(3 * time.Second)
	send(a, attempt)
	raw["share_host"] = false
	raw["build"] = "26.D22.A30"
	raw["base"] = "C:/secret"
	raw["configuration"] = "file=secret"
	raw["continued"] = true
	send(b, uuid.NewString())
	forms := l.monitorForms(now)
	if len(forms) != 2 {
		t.Fatal(forms)
	}
	for _, f := range forms {
		if f["instance"] == a[:8] {
			if f["connected_seconds"] != int64(3) || f["client_host"] != "TEST-PC" || f["epf_version"] != "26.D23.K50" ||
				!slices.Equal(f["client_ips"].([]string), []string{"192.0.2.1", "2001:db8::1"}) {
				t.Fatal(f)
			}
		} else if f["client_ips"] != nil || f["client_host"] != nil || f["registered_at"] != nil || f["base"] != nil || f["configuration"] != nil || f["epf_version"] != "26.D22.A30" {
			t.Fatal(f)
		}
	}
	status := object{}
	l.addPresenceLocked(status, now, true)
	data, _ := json.Marshal(status)
	if strings.Contains(string(data), "TEST-PC") || strings.Contains(string(data), "192.0.2.") {
		t.Fatal("monitor fields leaked")
	}
	raw = object{"enabled": false, "build": "26.D21.A30"}
	send(a, uuid.NewString())
	for _, f := range l.monitorForms(now) {
		if f["instance"] == a[:8] && (f["connected_seconds"] != int64(0) || f["client_host"] != nil || f["platform_version"] != nil) {
			t.Fatal(f)
		}
	}
}
func TestFileMonitorAllowlist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signal.json")
	raw := detailsFixture()
	raw["form_attempt"] = uuid.NewString()
	raw["continued"] = true
	read := func() formSignal {
		data, _ := json.Marshal(object{"version": 1, "build": "26.D23.K52", "state": "idle", "connection": raw, "seq": 12})
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		f, ok := readFormSignal(path)
		if !ok {
			t.Fatal("invalid signal")
		}
		return f
	}
	f := read()
	if f.firstReport || f.monitor.fields["client_host"] != "TEST-PC" || f.Connection["client_ips"] != nil || f.Connection["client_host"] != nil {
		t.Fatal(f)
	}
	raw["continued"] = false
	raw["client_host"] = "bad/host"
	raw["client_ips"] = make([]string, 9)
	f = read()
	if !f.firstReport || f.monitor.fields["client_host"] != nil || f.monitor.fields["client_ips"] != nil {
		t.Fatal(f)
	}
	delete(raw, "details_version")
	if read().monitor.fields["configuration"] != nil {
		t.Fatal("unnegotiated fields")
	}
	raw["enabled"] = false
	if read().monitor.fields != nil {
		t.Fatal("disabled report")
	}
}

func TestDVCUnnegotiatedDetails(t *testing.T) {
	h := testDVCHub(t)
	w := localDVC(t, h)
	m := testHello()
	m.Caps = append(slices.Clone(m.Caps), "monitor_details")
	sendDVC(t, w, dHello, m)
	welcome := receiveDVC(t, w, dWelcome)
	if slices.Contains(welcome["caps"].([]any), any("monitor_details")) {
		t.Fatal("no monitor")
	}
	sendDVC(t, w, dBound, object{"binding_id": m.Binding, "generation": welcome["generation"], "proxy_id": h.proxy, "details": detailsFixture()})
	if receiveDVC(t, w, dError)["code"] != "protocol_error" {
		t.Fatal("unsolicited details accepted")
	}
}

func TestDVCOptionalMonitorDetails(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		h := testDVCHub(t)
		h.connectMonitor(testDVCMonitor(t, true, nil))
		w := localDVC(t, h)
		m := testHello()
		if allowed {
			m.Caps = append(slices.Clone(m.Caps), "monitor_details")
		}
		sendDVC(t, w, dHello, m)
		welcome := receiveDVC(t, w, dWelcome)
		if slices.Contains(welcome["caps"].([]any), any("monitor_details")) != allowed {
			t.Fatal(welcome)
		}
		gen := welcome["generation"].(string)
		bound := object{"binding_id": m.Binding, "generation": gen, "proxy_id": h.proxy}
		if allowed {
			fields := detailsFixture()
			fields["enabled"] = false
			bound["details"] = fields
		}
		sendDVC(t, w, dBound, bound)
		readyDVC(t, h, w, gen)
		r := h.routes[m.Channel]
		if r.monitorView()["client_host"] != nil {
			t.Fatal("address visible in list")
		}
		view := r.monitorSnapshot(true)
		if (r.invoke(t.Context(), "get_channel_status", object{})["instances"].([]object)[0]["client_host"] == "TEST-PC") != allowed {
			t.Fatal("DVC details")
		}
		if (view["client_host"] == "TEST-PC") != allowed || view["registered_at"] == nil {
			t.Fatal(view)
		}
	}
}

func TestCompactConnectionReport(t *testing.T) {
	l := &lane{}
	l.registration.database = "db"
	id, attempt := uuid.NewString(), uuid.NewString()
	send := func(payload object) bool {
		l.registration.touch(id, attempt, time.Now())
		b, _ := json.Marshal(payload)
		return l.connectionHeader(base64.StdEncoding.EncodeToString(b), id, attempt)
	}
	full := detailsFixture()
	full["enabled"] = false
	full["form_attempt"] = attempt
	ref := object{"details_ref": attempt, "enabled": false, "approval_mode": "ask"}
	if send(ref) || !send(full) || !send(ref) || l.connection != nil {
		t.Fatal("cache negotiation")
	}
	row := object{}
	l.connectionInfo(row, time.Now(), "instances")
	f := row["instances"].([]object)[0]
	if f["base"] != "Демо" || f["client_host"] != "TEST-PC" || f["epf_version"] != "26.D23.K50" {
		t.Fatal(f)
	}
	ref["enabled"] = true
	if !send(ref) || l.connection["base"] != "Демо" || l.connection["client_host"] != nil {
		t.Fatal(l.connection)
	}
	row = object{}
	l.connectionInfo(row, time.Now().Add(time.Hour), "instances")
	if row["last_connection"].(object)["client_host"] != "TEST-PC" {
		t.Fatal(row)
	}
	attempt = uuid.NewString()
	ref["details_ref"] = attempt
	if send(ref) {
		t.Fatal("reused another attempt")
	}
}
