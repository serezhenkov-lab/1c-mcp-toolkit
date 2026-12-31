package rdplink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// Only armed after opening the TLS connection. Each send writes a single
// small frame. Drop one in transit without changing the protocol.
type interruptedPairPipe struct {
	net.Conn
	remaining int
}

func (c *interruptedPairPipe) Write(b []byte) (int, error) {
	if c.remaining > 0 {
		c.remaining--
		if c.remaining == 0 {
			c.Close()
			return 0, net.ErrClosed
		}
	}
	return c.Conn.Write(b)
}

func testInvitation(t *testing.T, pc, term *Profile, i *Invitation, recovery bool) (*PairChannel, *PairChannel) {
	t.Helper()
	left, right := net.Pipe()
	a, b := &interruptedPairPipe{Conn: left}, &interruptedPairPipe{Conn: right}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	t.Cleanup(func() { cancel(); a.Close(); b.Close() })
	got := make(chan *PairChannel, 1)
	go func() {
		q, e := term.OpenPair(ctx, b, i, recovery)
		if e != nil {
			t.Errorf("terminal TLS: %v", e)
		}
		got <- q
	}()
	pre := make([]byte, len(PairPreface))
	if _, e := io.ReadFull(a, pre); e != nil || string(pre) != PairPreface {
		t.Fatal("preamble")
	}
	p, e := pc.OpenPair(ctx, a, nil, false)
	if e != nil {
		t.Fatal(e)
	}
	q := <-got
	if q == nil || q.Label() != p.Label() {
		t.Fatal("mismatched labels")
	}
	return p, q
}

func TestInvitationInterrupted(t *testing.T) {
	pc, terminal := profiles(t)
	for step, name := range []string{"first", "response", "proof", "prepared", "saved"} {
		t.Run(name, func(t *testing.T) {
			inv, err := NewInvitation()
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(inv)
			if err != nil || string(body) != "{}" || strings.Contains(fmt.Sprint(inv), inv.code) {
				t.Fatal("invitation exposed")
			}
			a, b := testInvitation(t, pc, terminal, inv, false)
			sender := []*PairChannel{a, b}[step%2]
			sender.conn.NetConn().(*interruptedPairPipe).remaining = step/2 + 1
			prepared, saved := false, false
			reply := make(chan error, 1)
			go func() {
				reply <- b.Invite(t.Context(), inv, func(string, []byte) error { prepared = true; return nil })
			}()
			first := a.Confirm(t.Context(), "lab", inv.code, func(string, []byte) error { saved = true; return nil })
			second := <-reply
			if first == nil || second == nil || prepared != (step >= 3) || saved != (step == 4) {
				t.Fatal("inconsistent pair state", first, second, prepared, saved)
			}
			if prepared {
				c, d := testInvitation(t, pc, terminal, inv, true)
				go func() { reply <- c.AnswerSaved(func(string, []byte) bool { return saved }) }()
				err = d.CheckSaved("lab", pc.DER())
				if <-reply != nil || (err == nil) != saved {
					t.Fatal("recovery did not match storage")
				}
			}
		})
	}
}
func TestInvitationProtocol(t *testing.T) {
	pc, terminal := profiles(t)
	for _, mode := range []string{"ok", "locked", "wrong context", "prepare failure", "save failure", "lost response"} {
		t.Run(mode, func(t *testing.T) {
			inv, e := NewInvitation()
			if e != nil {
				t.Fatal(e)
			}
			client, server := testInvitation(t, pc, terminal, inv, false)
			if mode == "wrong context" {
				client.config.Context = []byte("different invitation")
			}
			prepared, saved := false, false
			result := make(chan error, 1)
			go func() {
				result <- server.Invite(t.Context(), inv, func(n string, b []byte) error {
					if mode == "prepare failure" || n != "test" || !bytes.Equal(b, pc.DER()) {
						return ErrDenied
					}
					prepared = true
					return nil
				})
			}()
			add := func(n string, b []byte) error {
				if mode == "save failure" || n != "test" || !bytes.Equal(b, terminal.DER()) {
					return ErrDenied
				}
				saved = true
				if mode == "lost response" {
					client.conn.NetConn().Close()
				}
				return nil
			}
			if client.Ping() != nil {
				t.Fatal("ping")
			}
			code := inv.code
			wrong := "000000"
			if wrong == code {
				wrong = "000001"
			}
			if mode == "ok" && client.Confirm(t.Context(), "test", wrong, add) != ErrCode {
				t.Fatal("wrong accepted")
			}
			if mode == "locked" || mode == "wrong context" {
				if mode == "locked" {
					code = wrong
				}
				for range MaxPairAttempts {
					if e = client.Confirm(t.Context(), "test", code, add); e != ErrCode {
						t.Fatal(e)
					}
				}
				e = client.Confirm(t.Context(), "test", inv.code, add)
			} else {
				e = client.Confirm(t.Context(), "test", code, add)
			}
			var other error
			select {
			case other = <-result:
			case <-time.After(3 * time.Second):
				t.Fatal("stuck")
			}
			switch mode {
			case "ok":
				if e != nil || other != nil || !saved || !prepared || client.Confirm(t.Context(), "test", code, add) != ErrExpired {
					t.Fatal(e, other)
				}
			case "lost response":
				if !saved || !prepared || e != ErrUncertain || other != ErrUncertain {
					t.Fatal(e, other)
				}
				pc2, term2 := testInvitation(t, pc, terminal, inv, true)
				go func() {
					result <- pc2.AnswerSaved(func(n string, raw []byte) bool { return n == "test" && bytes.Equal(raw, terminal.DER()) })
				}()
				if term2.CheckSaved("test", pc.DER()) != nil || <-result != nil {
					t.Fatal("recovery failed")
				}
			case "locked", "wrong context":
				if !errors.Is(e, ErrExpired) || other != ErrExpired || prepared || saved {
					t.Fatal(e, other)
				}
			default:
				if e != ErrConflict || other != ErrConflict || saved {
					t.Fatal(e, other)
				}
			}
		})
	}
}
func TestInvitationExpire(t *testing.T) {
	_, terminal := profiles(t)
	i, _ := NewInvitation()
	i.until = time.Now()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if _, e := terminal.OpenPair(t.Context(), a, i, false); e != ErrExpired {
		t.Fatal(e)
	}
}
