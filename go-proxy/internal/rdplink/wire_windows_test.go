package rdplink

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func profiles(t *testing.T) (*Profile, *Profile) {
	t.Helper()
	pc, e := openProfile(filepath.Join(t.TempDir(), "pc"), true, true)
	if e != nil {
		t.Fatal(e)
	}
	terminal, e := openProfile(filepath.Join(t.TempDir(), "term"), false, true)
	if e != nil {
		t.Fatal(e)
	}
	return pc, terminal
}
func trust(t *testing.T, a, b *Profile, name string) *Peer {
	t.Helper()
	cert := base64.StdEncoding.EncodeToString(b.DER())
	if a.Trust(name, cert, "bad") == nil {
		t.Fatal("unconfirmed fingerprint")
	}
	if err := a.Trust(name, cert, Fingerprint(b.DER())); err != nil {
		t.Fatal(err)
	}
	if a.Trust(name, cert, Fingerprint(b.DER())) == nil {
		t.Fatal("replaced existing pair")
	}
	p, e := a.Peer(name)
	if e != nil {
		t.Fatal(e)
	}
	return p
}
func TestPairAndRevoke(t *testing.T) {
	pc, terminal := profiles(t)
	if _, err := pc.Peer("lab"); err == nil {
		t.Fatal("implicitly trusted")
	}
	p := trust(t, pc, terminal, "lab")
	q := trust(t, terminal, pc, "pc")
	if p.PairID() != q.PairID() || p.Token == "" || q.Token != "" {
		t.Fatal("invalid binding")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	client := make(chan error, 1)
	go func() {
		c, e := terminal.ConnectTLS(ctx, b, q)
		if e == nil {
			e = Serve(ctx, c, []string{"status"}, func() string { return "online" }, nil)
		}
		client <- e
	}()
	pre := make([]byte, len(Preface))
	if _, e := io.ReadFull(a, pre); e != nil || string(pre) != Preface {
		t.Fatal("not an agent")
	}
	secure, remote, e := pc.AcceptTLS(ctx, a, []*Peer{p})
	if e != nil || remote != p {
		t.Fatal(e)
	}
	link, e := Accept(ctx, secure, []string{"status", "read"})
	if e != nil {
		t.Fatal(e)
	}
	if link.Supports("read") || link.State() != "online" {
		t.Fatal("wrong capabilities")
	}
	if err := pc.Revoke("lab"); err != nil || p.Trusted() {
		t.Fatal("revocation failed", err)
	}
	a.Close()
	select {
	case <-client:
	case <-time.After(2 * time.Second):
		t.Fatal("server leaked")
	}
}
func TestUnpaired(t *testing.T) {
	pc, term := profiles(t)
	_, other := profiles(t)
	q := trust(t, term, pc, "pc")
	p := trust(t, pc, other, "lab")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	a, b := net.Pipe()
	defer a.Close()
	go func() { defer b.Close(); term.ConnectTLS(ctx, b, q); io.Copy(io.Discard, b) }()
	if _, e := io.ReadFull(a, make([]byte, len(Preface))); e != nil {
		t.Fatal(e)
	}
	if _, _, e := pc.AcceptTLS(ctx, a, []*Peer{p}); e == nil {
		t.Fatal("untrusted terminal")
	}
}
func TestRejectInvalidGreeting(t *testing.T) {
	for _, h := range []Hello{{"form", 1, MaxFrame, "", []string{"status"}}, {"terminal", 2, MaxFrame, "", []string{"status"}}, {"terminal", 1, MaxFrame + 1, "", []string{"status"}}, {"terminal", 1, MaxFrame, "x", []string{"status"}}, {"terminal", 1, MaxFrame, "", []string{"status", "status"}}} {
		a, b := net.Pipe()
		go func() { defer b.Close(); send(b, h, MinFrame) }()
		if _, err := Accept(t.Context(), a, []string{"status"}); !errors.Is(err, ErrProtocol) {
			t.Fatal(err)
		}
		a.Close()
	}
	if receive(strings.NewReader("\xff\xff\xff\xff"), new(Hello), MinFrame) != ErrProtocol {
		t.Fatal("oversize")
	}
}
func TestControlPriorityAndPause(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	var paused atomic.Bool
	started, release := make(chan struct{}), make(chan struct{})
	order := make(chan string, 8)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	caps := []string{"status", "first", "file", "control", "fault"}
	go Serve(ctx, b, caps, func() string {
		if paused.Load() {
			return "paused"
		}
		return "online"
	}, func(ctx context.Context, m string, _ json.RawMessage) (json.RawMessage, error) {
		if m == "first" {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		if m == "fault" {
			return nil, errors.New("sensitive path")
		}
		order <- m
		return json.RawMessage("true"), nil
	})
	l, e := Accept(ctx, a, caps)
	if e != nil {
		t.Fatal(e)
	}
	go l.Call(ctx, "first", nil, true)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("no execution")
	}
	for i := 0; i < 2; i++ {
		l.bulk <- pending{ctx, "file", nil, nil, nil}
	}
	if _, e = l.Call(ctx, "file", nil, true); e != ErrFull {
		t.Fatal("missing backpressure")
	}
	l.control <- pending{ctx, "control", nil, nil, nil}
	skip := make(chan Reply, 1)
	l.control <- pending{ctx, "control", json.RawMessage(`"private"`), skip, func() bool { return false }}
	close(release)
	for _, m := range []string{"first", "control", "file", "file"} {
		select {
		case got := <-order:
			if got != m {
				t.Fatalf("%s vs %s", got, m)
			}
		case <-ctx.Done():
			t.Fatal("timeout")
		}
	}
	if v := <-skip; v.Code != "local_skip" {
		t.Fatal("issued after revocation")
	}
	if _, e = l.Call(ctx, "fault", nil, false); e != ErrDenied {
		t.Fatal("unsafe error")
	}
	paused.Store(true)
	if _, e = l.Call(ctx, "file", nil, true); e != ErrDenied || l.State() != "paused" {
		t.Fatal("paused")
	}
	paused.Store(false)
	if _, e = l.Call(ctx, "status", nil, false); e != nil || l.State() != "online" {
		t.Fatal("resumed")
	}
	cancel()
	select {
	case <-l.Done():
	case <-time.After(time.Second):
		t.Fatal("leak")
	}
}
