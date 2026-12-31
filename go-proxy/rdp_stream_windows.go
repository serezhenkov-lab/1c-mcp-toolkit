package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"time"

	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdplink"
)

type pluginKey struct{}
type pluginTag [16]byte
type agentReceiver func(context.Context, net.Conn, pluginTag)
type prefixedDVC struct {
	dvcStream
	reader io.Reader
}

func (s *prefixedDVC) Read(b []byte) (int, error) { return s.reader.Read(b) }
func (s *prefixedDVC) SetDeadline(t time.Time) error {
	if err := s.SetReadDeadline(t); err != nil {
		return err
	}
	return s.SetWriteDeadline(t)
}

type pipeAddr struct{}

func (pipeAddr) Network() string          { return "dvc" }
func (pipeAddr) String() string           { return rdpenv.Channel }
func (*prefixedDVC) LocalAddr() net.Addr  { return pipeAddr{} }
func (*prefixedDVC) RemoteAddr() net.Addr { return pipeAddr{} }

// Read no frame payload before routing. The old wire owns every byte of MCPD.
func splitDVC(ctx context.Context, p dvcStream, tag pluginTag, receive agentReceiver) dvcStream {
	var h [len(rdplink.Preface)]byte
	if p.SetReadDeadline(time.Now().Add(10*time.Second)) != nil {
		return nil
	}
	if _, err := io.ReadFull(p, h[:4]); err != nil {
		return nil
	}
	switch string(h[:4]) {
	case "MCPD":
		return &prefixedDVC{p, io.MultiReader(bytes.NewReader(h[:4]), p)}
	case "MCPA", "MCPJ":
		if receive == nil || tag == (pluginTag{}) {
			return nil
		}
		if _, err := io.ReadFull(p, h[4:]); err != nil {
			return nil
		}
		switch string(h[:]) {
		case rdplink.PairPreface:
			ctx = context.WithValue(ctx, invitationKey{}, true)
		case rdplink.Preface:
		default:
			return nil
		}
		receive(ctx, &prefixedDVC{p, p}, tag)
	}
	return nil
}
