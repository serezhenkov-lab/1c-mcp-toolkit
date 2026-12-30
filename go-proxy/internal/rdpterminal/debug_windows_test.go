package rdpterminal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
)

type testDebugProcess struct {
	simulatedProcess
	identity DebugIdentity
	calls    int
}

func (p *testDebugProcess) DebugIdentity(_ context.Context, number, port int) (DebugIdentity, error) {
	p.calls++
	if number != p.identity.Number || port != p.identity.Port {
		return DebugIdentity{}, rdplaunch.ErrDenied
	}
	return p.identity, nil
}

func TestTerminalDebugIdentity(t *testing.T) {
	stand := openJobs(t)
	r := stand.r
	p := &testDebugProcess{identity: DebugIdentity{
		BaseID: uuid.NewString(), TargetID: uuid.NewString(), SessionID: uuid.NewString(),
		Number: 42, Port: 18081, Type: "ManagedClient", Alias: "PrivateRef",
	}}
	p.status.Store(rdplaunch.Status{PID: 17, State: "running", Debug: "ready"})
	r.start = func(context.Context, rdplaunch.Config, rdplaunch.Request) (process, error) { return p, nil }
	owner := rdpops.Hash("owner")
	start := testLaunch(t)
	start.Start.Debug, start.Start.Toolkit, start.Start.Channel = true, "dvc", "Test"
	stand.expect(owner, "ensure_toolkit", start, rdpops.Running)
	q := DebugRequest{LaunchID: start.ID, Channel: "Test", Number: 42, Port: 18081}
	live := func() bool { return true }
	check := func(peer string, body any, valid func() bool, allowed bool) {
		t.Helper()
		request, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := r.debugIdentity(t.Context(), peer, request, valid)
		assertSanitized(t, raw)
		if allowed {
			var got DebugIdentity
			if err != nil || rdplink.Decode(raw, &got) != nil || got != p.identity {
				t.Fatal("missing or changed identity")
			}
		} else if !errors.Is(err, rdplink.ErrDenied) || len(raw) != 0 {
			t.Fatal("expected refusal without identity")
		}
	}
	check(rdpops.Hash("other"), q, live, false)
	check(owner, q, func() bool { return false }, false)
	check(owner, struct {
		DebugRequest
		PID int `json:"pid"`
	}{q, 17}, live, false)
	for _, change := range []func(*DebugRequest){
		func(q *DebugRequest) { q.LaunchID = nextID(t) },
		func(q *DebugRequest) { q.Channel = "test" },
		func(q *DebugRequest) { q.Channel = "" },
		func(q *DebugRequest) { q.Number = 0 },
		func(q *DebugRequest) { q.Port = 65536 },
	} {
		bad := q
		change(&bad)
		check(owner, bad, live, false)
	}
	if p.calls != 0 {
		t.Fatal("probe before authorization")
	}
	check(owner, q, live, true)
	wrong := q
	wrong.Port++
	check(owner, wrong, live, false)
	check(owner, q, func() bool { return p.calls == 2 }, false)
	if p.calls != 3 {
		t.Fatal("revocation test did not reach the probe")
	}
	for _, raw := range [][]byte{stand.call(owner, "list_processes", nil, nil, nil), stand.call(owner, "task_status", start.ID, nil, nil)} {
		for _, secret := range []string{p.identity.BaseID, p.identity.SessionID, p.identity.TargetID, p.identity.Alias} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatal("debug identity leaked through a public receipt")
			}
		}
	}
	if _, err := r.log.Update(owner, start.ID, rdpops.Succeeded); err != nil {
		t.Fatal(err)
	}
	check(owner, q, live, false)
	start.ID, start.Start.Debug = nextID(t), false
	stand.expect(owner, "ensure_toolkit", start, rdpops.Running)
	q.LaunchID = start.ID
	check(owner, q, live, false)
	if p.calls != 3 {
		t.Fatal("terminal or non-debug job probed")
	}
}
