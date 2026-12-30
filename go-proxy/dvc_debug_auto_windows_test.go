package main

import (
	"testing"

	"github.com/google/uuid"
	"toolkit-proxy/internal/rdpterminal"
)

func TestDVCDebugAutoSettings(t *testing.T) {
	m := controlHello()
	c := testDVCConfig(m)
	c.AutoInfobaseID, c.InfobaseID = true, ""
	cfg := defaultSettings()
	cfg.RDP = true
	check := func(want bool) {
		t.Helper()
		cfg.DebugDVCChannels = map[string]dvcDebugConfig{m.Channel: c}
		if err := cfg.validateDebugDVCChannels(); (err == nil) != want {
			t.Fatalf("validation error %v, expected valid=%t", err, want)
		}
	}
	check(true)
	c.InfobaseID = uuid.NewString()
	check(false)
	c.InfobaseID, c.ShareLocalProfiles = "", true
	check(false)
	c.ShareLocalProfiles, c.AutoInfobaseID = false, false
	check(false)
	c.AutoInfobaseID, c.Port = true, 80
	check(false)
}

func TestDVCDebugAutoProof(t *testing.T) {
	cfg := dvcDebugConfig{AutoInfobaseID: true, Port: 18081}
	id := rdpterminal.DebugIdentity{TargetID: uuid.NewString(), SessionID: uuid.NewString(), BaseID: uuid.NewString(),
		Number: 7, Port: cfg.Port, Type: "ManagedClient", Alias: "Тест_1"}
	proof := agentDebugProof{terminal: &agentTerminal{}, launch: uuid.NewString()}
	d := &dvcDebugger{config: cfg, number: id.Number}
	d.acceptIdentity(proof, id)
	if d.proof != nil {
		t.Fatal("cluster alias requires native disconnect cleanup support")
	}
	d.aliasSupported = true
	for _, change := range []func(*rdpterminal.DebugIdentity){
		func(v *rdpterminal.DebugIdentity) { v.BaseID = uuid.Nil.String() },
		func(v *rdpterminal.DebugIdentity) { v.TargetID = "" },
		func(v *rdpterminal.DebugIdentity) { v.SessionID = "bad" },
		func(v *rdpterminal.DebugIdentity) { v.Port++ },
		func(v *rdpterminal.DebugIdentity) { v.Number++ },
		func(v *rdpterminal.DebugIdentity) { v.Type = "Server" },
		func(v *rdpterminal.DebugIdentity) { v.Alias = "a</infoBaseAlias>" },
	} {
		bad := id
		change(&bad)
		d.acceptIdentity(proof, bad)
		if d.proof != nil {
			t.Fatal("invalid agent response authorized a client")
		}
	}
	target := dbgsTarget{ID: id.TargetID, SessionID: id.SessionID, BaseID: id.BaseID, Type: id.Type, Number: id.Number, Alias: id.Alias}
	if d.pinClient(target) == nil {
		t.Fatal("unverified target accepted")
	}
	d.acceptIdentity(proof, id)
	if d.proof == nil || d.pinClient(target) != nil {
		t.Fatal("verified client refused")
	}
	for _, change := range []func(*rdpterminal.DebugIdentity){
		func(v *rdpterminal.DebugIdentity) { v.BaseID = uuid.NewString() },
		func(v *rdpterminal.DebugIdentity) { v.TargetID = uuid.NewString() },
		func(v *rdpterminal.DebugIdentity) { v.SessionID = uuid.NewString() },
		func(v *rdpterminal.DebugIdentity) { v.Type = "Client" },
		func(v *rdpterminal.DebugIdentity) { v.Alias = "DefAlias" },
	} {
		bad := id
		change(&bad)
		d.acceptIdentity(proof, bad)
		other := dbgsTarget{ID: bad.TargetID, SessionID: bad.SessionID, BaseID: bad.BaseID, Type: bad.Type, Number: bad.Number, Alias: bad.Alias}
		if d.pinClient(other) == nil || d.pinClient(target) != nil {
			t.Fatal("identity changed during one DVC generation")
		}
	}
}
