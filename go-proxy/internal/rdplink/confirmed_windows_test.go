package rdplink

import (
	"context"
	"encoding/json"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestConfirmedScope(t *testing.T) {
	pc, term := profiles(t)
	_, other := profiles(t)
	p := trust(t, pc, term, "one")
	q := trust(t, pc, other, "two")
	if _, _, e := ConfirmedAccess(nil); e == nil {
		t.Fatal("unpaired access")
	}
	a, roots, err := ConfirmedAccess(p)
	if err != nil || !a.CheckRoots(p, roots) || a.CheckRoots(q, roots) {
		t.Fatal("wrong pairing", err)
	}
	_, otherRoots, err := ConfirmedAccess(q)
	if err != nil || roots.Send == otherRoots.Send || a.CheckRoots(p, otherRoots) {
		t.Fatal("cross-pair roots")
	}
	caps, err := a.Caps(nil)
	if err != nil || slices.ContainsFunc(caps, FormMethod) || !slices.Contains(caps, "archive_files") || !slices.Contains(caps, "debug_toolkit") {
		t.Fatal(caps, err)
	}
	if _, err = a.Caps([]string{"list"}); err == nil {
		t.Fatal("merged an old grant")
	}
	for _, bad := range []Access{{ConfirmedPair: "1"}, {ConfirmedPair: p.PairID(), Mode: "development", Isolated: true}} {
		if _, err = bad.Caps(nil); err == nil {
			t.Fatal("partial configuration")
		}
	}
	if pc.Revoke("one") != nil || a.Matches(p) {
		t.Fatal("revoked access")
	}
}

func TestConfirmedRequiresBoth(t *testing.T) {
	bundle := Access{ConfirmedPair: strings.Repeat("1", 64)}
	legacy := Access{}
	for _, pair := range [][2]Access{{legacy, bundle}, {bundle, legacy}, {bundle, bundle}, {legacy, legacy}} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		c, d := net.Pipe()
		caps := func(a Access, pc bool) []string {
			c, e := a.Caps(nil)
			if e != nil {
				t.Fatal(e)
			}
			return a.Handshake(append(c, "screenshot"), pc)
		}
		greeting := caps(pair[1], false)
		stopped := make(chan error, 1)
		go func() {
			stopped <- Serve(ctx, d, greeting, func() string { return "online" }, func(context.Context, string, json.RawMessage) (json.RawMessage, error) { panic("unexpected dispatch") })
		}()
		link, err := Accept(ctx, c, caps(pair[0], true))
		if pair[0] != pair[1] {
			if err != ErrDenied || link != nil {
				t.Fatal("one-sided consent")
			}
		} else if err != nil || !link.Supports("screenshot") || link.Supports("copy_file") != (pair[0] == bundle) {
			t.Fatal("negotiated rights", err)
		}
		c.Close()
		cancel()
		<-stopped
	}
}

func TestConfirmedTerminalRejectsDroppedMarker(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	stop := make(chan error, 1)
	go func() {
		stop <- Serve(t.Context(), b, []string{"status", confirmedBundle}, func() string { return "online" }, nil)
	}()
	var h Hello
	if receive(a, &h, MinFrame) != nil {
		t.Fatal("missing hello")
	}
	h.Session = "a843378e-23cc-409a-ae40-6878ba283b62"
	h.Role = "proxy"
	h.Caps = []string{"status"}
	if send(a, h, MinFrame) != nil || <-stop != ErrProtocol {
		t.Fatal("accepted an older proxy")
	}
}
