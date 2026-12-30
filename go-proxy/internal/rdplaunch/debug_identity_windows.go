package rdplaunch

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// DebugTargetId has no Windows PID. In addition to checking the owned
// listener, require both sides of an established loopback connection from
// this specific client to this specific dbgs. A foreign client disqualifies
// a supposedly dedicated listener, even before it registers a target.
func (s *debugSession) connected(pid uint32) bool {
	const ownerPIDConnections = 4
	return debugConnection(ownerTCPTable(ownerPIDConnections), s.port, pid, s.server.pid)
}

func debugConnection(buf []byte, port uint16, client, server uint32) bool {
	const row, established, loopback = 24, 5, 0x7f000001
	if client == 0 || server == 0 || len(buf) < 4 || binary.LittleEndian.Uint32(buf) > uint32((len(buf)-4)/row) {
		return false
	}
	pairs := map[uint16]byte{}
	for i := uint32(0); i < binary.LittleEndian.Uint32(buf); i++ {
		b := buf[4+i*row:][:row]
		if binary.LittleEndian.Uint32(b) != established || binary.BigEndian.Uint32(b[4:]) != loopback || binary.BigEndian.Uint32(b[12:]) != loopback {
			continue
		}
		local, remote := binary.BigEndian.Uint16(b[8:]), binary.BigEndian.Uint16(b[16:])
		pid := binary.LittleEndian.Uint32(b[20:])
		switch {
		case remote == port:
			if pid != client {
				return false
			}
			pairs[local] |= 1
		case local == port:
			if pid != server {
				return false
			}
			pairs[remote] |= 2
		}
	}
	for _, sides := range pairs {
		if sides == 3 {
			return true
		}
	}
	return false
}

// These fields are private to the authenticated control connection. In
// particular the server alias must come from the selected registration.
type DebugIdentity struct {
	BaseID    string `json:"base_id"`
	TargetID  string `json:"target_id"`
	SessionID string `json:"session_id"`
	Number    int    `json:"number"`
	Port      int    `json:"port"`
	Type      string `json:"type"`
	Alias     string `json:"alias"`
}

// ValidFor is checked on both sides of the private control connection.
func (id DebugIdentity) ValidFor(number, port int) bool {
	if id.Number != number || number < 1 || number > 2147483647 || id.Port != port || port < 1024 || port > 65535 ||
		(id.Type != "Client" && id.Type != "ManagedClient") || !validRef.MatchString(id.Alias) || strings.TrimSpace(id.Alias) != id.Alias {
		return false
	}
	for _, v := range []string{id.BaseID, id.TargetID, id.SessionID} {
		if !validID.MatchString(v) || v == uuid.Nil.String() {
			return false
		}
	}
	return true
}

type debugClient struct {
	client string
	alias  string
	server bool
	login  [32]byte
}

func expectedDebugClient(client, user, ref string) debugClient {
	expected := debugClient{client: client, alias: "DefAlias", login: sha256.Sum256([]byte(strings.ToLower(user)))}
	if ref != "" {
		expected.alias, expected.server = ref, true
	}
	return expected
}

type debugTarget struct {
	ID        string `xml:"id"`
	Type      string `xml:"targetType"`
	Number    int    `xml:"seanceNo"`
	SessionID string `xml:"seanceId"`
	BaseID    string `xml:"infoBaseInstanceID"`
	Alias     string `xml:"infoBaseAlias"`
	Server    string `xml:"isServerInfoBase"`
	User      string `xml:"userName"`
}

func (d debugClient) identify(rows []debugTarget, number, port int) (DebugIdentity, error) {
	var client debugTarget
	for _, t := range rows {
		switch t.Type {
		case "Client", "ManagedClient":
			// A second client, even in a different session, is unexpected
			// on a service dedicated to exactly one agent launch.
			if client.Type != "" {
				return DebugIdentity{}, ErrDenied
			}
			client = t
		case "WEBClient", "COMConnector":
			return DebugIdentity{}, ErrDenied
		}
	}
	// 8.5.1 reports "undefined" even for a file client. A contradictory
	// flag is a mismatch, but this field alone cannot establish identity.
	if !(d.client == "1cv8c" && client.Type == "ManagedClient" || d.client == "1cv8" && client.Type == "Client") ||
		client.Number != number || number <= 0 || number > 2147483647 ||
		client.Server != "undefined" && client.Server != strconv.FormatBool(d.server) || !strings.EqualFold(client.Alias, d.alias) ||
		client.User == "" || sha256.Sum256([]byte(strings.ToLower(client.User))) != d.login {
		return DebugIdentity{}, ErrDenied
	}
	identity := DebugIdentity{
		BaseID: strings.ToLower(client.BaseID), TargetID: strings.ToLower(client.ID), SessionID: strings.ToLower(client.SessionID),
		Number: number, Type: client.Type, Alias: d.alias, Port: port,
	}
	if !identity.ValidFor(number, port) {
		return DebugIdentity{}, ErrDenied
	}
	return identity, nil
}

// DebugIdentity uses only the handles and endpoint retained by Start. Neither
// a request nor a target reported by dbgs can supply a PID, alias or URL.
func (p *Process) DebugIdentity(ctx context.Context, number, port int) (DebugIdentity, error) {
	p.mu.Lock()
	s := p.debug
	p.mu.Unlock()
	if s == nil || int(s.port) != port || port < 1024 || number <= 0 || number > 2147483647 || ctx.Err() != nil {
		return DebugIdentity{}, ErrDenied
	}
	owned := func() bool {
		st := p.status(noWindow)
		return st.State == "running" && st.Debug == "ready" && s.connected(st.PID)
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var rows []debugTarget
	if !owned() || !s.inspect(ctx, s.expected.alias, &rows) || !owned() || ctx.Err() != nil {
		return DebugIdentity{}, ErrDenied
	}
	return s.expected.identify(rows, number, int(s.port))
}
