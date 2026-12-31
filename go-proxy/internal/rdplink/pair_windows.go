package rdplink

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
	"regexp"
	"time"

	"github.com/bytemare/opaque"
)

// A separate stream type. No frame on this connection is ever sent to Serve.
const PairPreface = "MCPJ\x01\x01\x00\x00"
const pairALPN = "1c-toolkit/pair-1"
const pairLimit = 4096
const PairLifetime = 5 * time.Minute
const MaxPairAttempts = 3

var (
	ErrCode      = errors.New("pair_code")
	ErrExpired   = errors.New("pair_expired")
	ErrConflict  = errors.New("pair_conflict")
	ErrUncertain = errors.New("pair_unconfirmed")
	pairID       = regexp.MustCompile("^[0-9a-f]{32}$")
	pairCode     = regexp.MustCompile("^[0-9]{6}$")
)

// Neither the invitation code nor the local OPAQUE record is serializable.
type Invitation struct {
	id, code string
	until    time.Time
}

func NewInvitation() (*Invitation, error) {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		return nil, e
	}
	n, e := rand.Int(rand.Reader, big.NewInt(1000000))
	if e != nil {
		return nil, e
	}
	return &Invitation{hex.EncodeToString(b[:]), fmt.Sprintf("%06d", n), time.Now().Add(PairLifetime)}, nil
}
func (i *Invitation) String() string            { return "pair invitation" }
func (i *Invitation) Display() (string, string) { return i.id[:8], i.code }

type pairGreeting struct {
	DER      []byte
	ID       string
	Recovery bool
}
type pairMessage struct {
	Step string
	Data []byte
	Name string
}
type PairChannel struct {
	conn     *tls.Conn
	peer     []byte
	config   *opaque.Configuration
	id       string
	recovery bool
	deadline time.Time
	attempts int
	done     bool
}

func (p *PairChannel) Label() string    { return p.id[:8] }
func (p *PairChannel) Until() time.Time { return p.deadline }
func (p *PairChannel) Recovery() bool   { return p.recovery }
func (p *PairChannel) Ended() bool {
	return p.done || p.attempts >= MaxPairAttempts || !time.Now().Before(p.deadline)
}

// The initial pins are untrusted. TLS proves possession only. OPAQUE then
// authenticates the specific TLS channel, invitation and both identities.
func (p *Profile) OpenPair(ctx context.Context, c net.Conn, inv *Invitation, recovery bool) (*PairChannel, error) {
	if p.PC != (inv == nil) || c.SetDeadline(time.Now().Add(10*time.Second)) != nil {
		return nil, ErrDenied
	}
	var remote pairGreeting
	until := time.Now().Add(PairLifetime)
	if p.PC {
		if receive(c, &remote, pairLimit) != nil || !pairID.MatchString(remote.ID) {
			return nil, ErrProtocol
		}
		if send(c, pairGreeting{p.DER(), remote.ID, remote.Recovery}, pairLimit) != nil {
			return nil, ErrLost
		}
	} else {
		if !time.Now().Before(inv.until) {
			return nil, ErrExpired
		}
		until = inv.until
		if writeAll(c, []byte(PairPreface)) != nil ||
			send(c, pairGreeting{p.DER(), inv.id, recovery}, pairLimit) != nil ||
			receive(c, &remote, pairLimit) != nil || remote.ID != inv.id || remote.Recovery != recovery {
			return nil, ErrProtocol
		}
	}
	cert, e := validateDER(remote.DER, !p.PC)
	if e != nil {
		return nil, ErrDenied
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{p.Self}, NextProtos: []string{pairALPN},
		SessionTicketsDisabled: true, RootCAs: pool, ClientCAs: pool,
		VerifyConnection: func(s tls.ConnectionState) error {
			if s.NegotiatedProtocol != pairALPN || len(s.PeerCertificates) != 1 || !bytes.Equal(s.PeerCertificates[0].Raw, remote.DER) {
				return ErrDenied
			}
			return nil
		}}
	var ch *tls.Conn
	if p.PC {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		ch = tls.Server(c, cfg)
	} else {
		cfg.ServerName = serverName
		ch = tls.Client(c, cfg)
	}
	if ch.HandshakeContext(ctx) != nil || ch.SetDeadline(until) != nil {
		return nil, ErrDenied
	}
	state := ch.ConnectionState()
	binding, e := state.ExportKeyingMaterial("EXPORTER-1C-Toolkit-Pair-v1", []byte(remote.ID), 32)
	if e != nil {
		return nil, ErrDenied
	}
	conf := opaque.DefaultConfiguration()
	conf.Context = binding
	return &PairChannel{conn: ch, peer: remote.DER, config: conf, id: remote.ID, recovery: remote.Recovery, deadline: until}, nil
}

func (p *PairChannel) read(step string) (pairMessage, error) {
	var m pairMessage
	if receive(p.conn, &m, pairLimit) != nil || m.Step != step {
		return pairMessage{}, ErrProtocol
	}
	return m, nil
}
func (p *PairChannel) write(step string, data []byte, name string) error {
	return send(p.conn, pairMessage{step, data, name}, pairLimit)
}

// Only the terminal performs registration, entirely in memory. Neither
// registration traffic nor a password verifier is sent over the DVC.
func (p *PairChannel) register(code string) (*opaque.Server, *opaque.ClientRecord, error) {
	server, e := p.config.Server()
	if e != nil {
		return nil, nil, ErrDenied
	}
	priv, pub := p.config.KeyGen()
	if server.SetKeyMaterial(&opaque.ServerKeyMaterial{Identity: []byte("terminal"), PrivateKey: priv,
		PublicKeyBytes: pub.Encode(), OPRFGlobalSeed: p.config.GenerateOPRFSeed()}) != nil {
		return nil, nil, ErrDenied
	}
	client, e := p.config.Client()
	if e != nil {
		return nil, nil, ErrDenied
	}
	req, e := client.RegistrationInit([]byte(code))
	if e != nil {
		return nil, nil, ErrDenied
	}
	id := opaque.RandomBytes(64)
	resp, e := server.RegistrationResponse(req, id, nil)
	if e != nil {
		return nil, nil, ErrDenied
	}
	record, _, e := client.RegistrationFinalize(resp, []byte("pc"), []byte("terminal"))
	if e != nil {
		return nil, nil, ErrDenied
	}
	return server, &opaque.ClientRecord{CredentialIdentifier: id, ClientIdentity: []byte("pc"), RegistrationRecord: record}, nil
}

// Invite is single-threaded. Every KE1 consumes one attempt, even on abort.
// prepare persists only an inert pending record. A lost final reply is not
// permission to run commands. Recovery checks the pinned PC first.
func (p *PairChannel) Invite(ctx context.Context, inv *Invitation, prepare func(string, []byte) error) error {
	if inv == nil || inv.id != p.id || p.recovery || p.done {
		return ErrDenied
	}
	server, record, e := p.register(inv.code)
	if e != nil {
		return e
	}
	for !p.Ended() {
		var m pairMessage
		if receive(p.conn, &m, pairLimit) != nil {
			return ErrLost
		}
		if m.Step == "ping" {
			if p.write("pong", nil, "") != nil {
				return ErrLost
			}
			continue
		}
		if m.Step != "ke1" || !ValidName.MatchString(m.Name) {
			return ErrProtocol
		}
		p.attempts++
		first, e := server.Deserialize.KE1(m.Data)
		if e != nil {
			return ErrProtocol
		}
		second, out, e := server.GenerateKE2(first, record)
		if e != nil || p.write("ke2", second.Serialize(), "") != nil {
			return ErrLost
		}
		last, e := p.read("ke3")
		if e != nil {
			return e
		}
		third, e := server.Deserialize.KE3(last.Data)
		if e != nil || server.LoginFinish(third, out.ClientMAC) != nil {
			if p.write("invalid", nil, "") != nil {
				return ErrLost
			}
			continue
		}
		p.done = true
		if ctx.Err() != nil || !time.Now().Before(p.deadline) {
			return ErrExpired
		}
		if prepare(m.Name, p.peer) != nil {
			_ = p.write("conflict", nil, "")
			return ErrConflict
		}
		if p.write("prepared", nil, "") != nil {
			return ErrUncertain
		}
		return p.result()
	}
	return ErrExpired
}
func (p *PairChannel) Ping() error {
	until := time.Now().Add(5 * time.Second)
	if p.deadline.Before(until) {
		until = p.deadline
	}
	if p.conn.SetDeadline(until) != nil || p.write("ping", nil, "") != nil {
		return ErrLost
	}
	if _, e := p.read("pong"); e != nil {
		return ErrLost
	}
	return p.conn.SetDeadline(p.deadline)
}
func (p *PairChannel) result() error {
	var r pairMessage
	if receive(p.conn, &r, pairLimit) != nil {
		return ErrUncertain
	}
	switch r.Step {
	case "saved":
		return nil
	case "refused":
		return ErrConflict
	}
	return ErrUncertain
}

// Confirm runs only on the PC after the local owner selects this invitation.
func (p *PairChannel) Confirm(ctx context.Context, name, code string, save func(string, []byte) error) error {
	if p.recovery || p.Ended() || ctx.Err() != nil {
		return ErrExpired
	}
	if !ValidName.MatchString(name) || !pairCode.MatchString(code) {
		return ErrDenied
	}
	p.attempts++
	client, e := p.config.Client()
	if e != nil {
		return ErrDenied
	}
	first, e := client.GenerateKE1([]byte(code))
	if e != nil || p.write("ke1", first.Serialize(), name) != nil {
		return ErrLost
	}
	response, e := p.read("ke2")
	if e != nil {
		return e
	}
	second, e := client.Deserialize.KE2(response.Data)
	if e != nil {
		return ErrProtocol
	}
	third, _, _, e := client.GenerateKE3(second, []byte("pc"), []byte("terminal"))
	if e != nil {
		if p.write("ke3", nil, "") != nil {
			return ErrLost
		}
		if _, err := p.read("invalid"); err != nil {
			return err
		}
		return ErrCode
	}
	p.done = true
	if p.write("ke3", third.Serialize(), "") != nil {
		return ErrLost
	}
	var ack pairMessage
	if receive(p.conn, &ack, pairLimit) != nil {
		return ErrLost
	}
	if ack.Step == "conflict" {
		return ErrConflict
	}
	if ack.Step != "prepared" {
		return ErrDenied
	}
	if ctx.Err() != nil || !time.Now().Before(p.deadline) || save(name, p.peer) != nil {
		_ = p.write("refused", nil, "")
		return ErrConflict
	}
	if p.write("saved", nil, "") != nil {
		return ErrUncertain
	}
	return nil
}

// Recovery has no save callback. It cannot create, rename or reopen a pair.
func (p *PairChannel) CheckSaved(name string, der []byte) error {
	if !p.recovery || !bytes.Equal(der, p.peer) || !ValidName.MatchString(name) {
		return ErrDenied
	}
	if p.write("check", nil, name) != nil {
		return ErrLost
	}
	return p.result()
}
func (p *PairChannel) AnswerSaved(check func(string, []byte) bool) error {
	if !p.recovery {
		return ErrDenied
	}
	if p.conn.SetDeadline(time.Now().Add(10*time.Second)) != nil {
		return ErrLost
	}
	m, e := p.read("check")
	if e != nil || !ValidName.MatchString(m.Name) {
		return ErrProtocol
	}
	if check(m.Name, p.peer) {
		return p.write("saved", nil, "")
	}
	return p.write("refused", nil, "")
}
