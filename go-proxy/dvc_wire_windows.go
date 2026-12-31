package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	dHello byte = iota + 1
	dWelcome
	dResume
	dState
	dSynced
	dReady
	dRequest
	dResult
	dAck
	dPing
	dPong
	dError
	dClose
	dClosed
	dProgress
	dBound
	dReconciled
	dDebugRequest
	dDebugResponse
)

type dvcLimits struct {
	Fragment int `json:"fragment"`
	Request  int `json:"request"`
	Result   int `json:"result"`
	Control  int `json:"control"`
	Credit   int `json:"credit"`
}

var dvcMax = dvcLimits{16384, 1 << 20, 4 << 20, 16384, 1}

func (l *dvcLimits) negotiate() bool {
	if l.Fragment < 4096 || l.Fragment&(l.Fragment-1) != 0 || l.Request < 4096 || l.Result < 4096 || l.Control < 4096 || l.Credit != 1 {
		return false
	}
	l.Fragment = min(l.Fragment, dvcMax.Fragment)
	l.Request = min(l.Request, dvcMax.Request)
	l.Result = min(l.Result, dvcMax.Result)
	l.Control = min(l.Control, dvcMax.Control)
	return true
}
func (l dvcLimits) limit(kind byte) int {
	switch kind {
	case dResult:
		return l.Result + 4096
	case dRequest:
		return l.Request
	case dDebugRequest:
		return 400 << 10
	case dDebugResponse:
		return 4 << 20
	}
	return l.Control
}

type dvcStream interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}
type dvcWire struct {
	debugRelay         bool
	pipe               dvcStream
	lim                dvcLimits
	incoming, outgoing uint32
	memory             *atomic.Int64
}
type dvcPacket struct {
	kind byte
	raw  []byte
	err  error
}

var errFragment = errors.New("bad_fragment")
var errDVCProtocol = errors.New("protocol_error")
var errDVCSize = errors.New("message_too_large")

// Exactly one reader and one writer per stream. No allocation based on
// untrusted total until the first header and the shared budget are checked.
func (w *dvcWire) read(until time.Time) (byte, []byte, error) {
	var header [24]byte
	var data []byte
	var kind byte
	if err := w.pipe.SetReadDeadline(until); err != nil {
		return 0, nil, err
	}
	if _, err := io.ReadFull(w.pipe, header[:1]); err != nil {
		return 0, nil, err
	}
	end := time.Now().Add(30 * time.Second)
	if until.Before(end) {
		end = until
	}
	get := func(b []byte) error {
		for len(b) > 0 {
			stop := time.Now().Add(5 * time.Second)
			if end.Before(stop) {
				stop = end
			}
			if err := w.pipe.SetReadDeadline(stop); err != nil {
				return err
			}
			n, err := w.pipe.Read(b)
			b = b[n:]
			if len(b) == 0 {
				return nil
			}
			if err != nil {
				return err
			}
			if n == 0 {
				return io.ErrNoProgress
			}
		}
		return nil
	}
	for offset := 0; ; {
		b := header[:]
		if offset == 0 {
			b = b[1:]
		}
		if err := get(b); err != nil {
			return 0, nil, err
		}
		if string(header[:4]) != "MCPD" || header[4] != 1 || header[5] < 1 || header[5] > dDebugResponse ||
			header[5] > dReconciled && !w.debugRelay || header[6] != 0 || header[7] != 0 {
			return 0, nil, errDVCProtocol
		}
		u := binary.BigEndian.Uint32
		total, off, size := int(u(header[12:])), int(u(header[16:])), int(u(header[20:]))
		if total <= 0 || total > w.lim.limit(header[5]) {
			return 0, nil, errDVCSize
		}
		if w.incoming == ^uint32(0) || u(header[8:]) != w.incoming+1 || off != offset || off >= total || size != min(w.lim.Fragment, total-off) {
			return 0, nil, errFragment
		}
		if offset == 0 {
			if w.memory != nil {
				used := w.memory.Add(int64(total))
				defer w.memory.Add(-int64(total))
				if used > 64<<20 {
					return 0, nil, errors.New("backpressure")
				}
			}
			kind = header[5]
			data = make([]byte, total)
		} else if kind != header[5] || total != len(data) {
			return 0, nil, errFragment
		}
		if err := get(data[off : off+size]); err != nil {
			return 0, nil, err
		}
		offset += size
		if offset == total {
			w.incoming++
			if !dvcJSON(data) {
				return 0, nil, errDVCProtocol
			}
			return kind, data, nil
		}
	}
}
func (w *dvcWire) send(kind byte, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.write(kind, data)
}
func (w *dvcWire) write(kind byte, data []byte) error {
	if len(data) == 0 || len(data) > w.lim.limit(kind) {
		return errDVCSize
	}
	if w.outgoing == ^uint32(0) {
		return errDVCProtocol
	}
	w.outgoing++
	buf := make([]byte, 24+min(w.lim.Fragment, len(data)))
	copy(buf, "MCPD")
	buf[4] = 1
	buf[5] = kind
	put := binary.BigEndian.PutUint32
	put(buf[8:], w.outgoing)
	put(buf[12:], uint32(len(data)))
	end := time.Now().Add(30 * time.Second)
	for off := 0; off < len(data); {
		n := copy(buf[24:], data[off:])
		put(buf[16:], uint32(off))
		put(buf[20:], uint32(n))
		stop := time.Now().Add(5 * time.Second)
		if end.Before(stop) {
			stop = end
		}
		if err := w.pipe.SetWriteDeadline(stop); err != nil {
			return err
		}
		written, err := w.pipe.Write(buf[:24+n])
		if err != nil {
			return err
		}
		if written != 24+n {
			return io.ErrShortWrite
		}
		off += n
	}
	return nil
}

// encoding/json alone accepts duplicate keys and silently replaces malformed
// UTF-16 escape pairs. Reject those before decoding protocol fields.
func dvcJSON(data []byte) bool {
	if !utf8.Valid(data) || len(data) < 2 || data[0] != '{' || data[len(data)-1] != '}' || !json.Valid(data) {
		return false
	}
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		i++
		if data[i] != 'u' {
			continue
		}
		if data[i+1] == 'd' || data[i+1] == 'D' {
			high := bytes.IndexByte([]byte("89aAbB"), data[i+2]) >= 0
			low := bytes.IndexByte([]byte("cCdDeEfF"), data[i+2]) >= 0
			if low {
				return false
			}
			if high {
				if i+10 >= len(data) || data[i+5] != '\\' || data[i+6] != 'u' || (data[i+7] != 'd' && data[i+7] != 'D') || bytes.IndexByte([]byte("cCdDeEfF"), data[i+8]) < 0 {
					return false
				}
				i += 6
			}
		}
		i += 4
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var value func(int) bool
	value = func(depth int) bool {
		t, e := d.Token()
		if e != nil {
			return false
		}
		open, isContainer := t.(json.Delim)
		if !isContainer {
			return true
		}
		if depth >= 64 {
			return false
		}
		seen := map[string]bool{}
		for d.More() {
			if open == '{' {
				key, e := d.Token()
				k, ok := key.(string)
				if e != nil || !ok || seen[k] {
					return false
				}
				seen[k] = true
			}
			if !value(depth + 1) {
				return false
			}
		}
		_, e = d.Token()
		return e == nil
	}
	return value(0)
}

// Field names are case-sensitive on the wire (encoding/json structs alone
// would also accept "Generation"). Keep operation fields out of READY, etc.
func dvcFields(raw []byte, required string, optional ...string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for _, k := range strings.Fields(required) {
		if len(fields[k]) == 0 || bytes.Equal(fields[k], []byte("null")) {
			return false
		}
		delete(fields, k)
	}
	for _, k := range optional {
		if bytes.Equal(fields[k], []byte("null")) {
			return false
		}
		delete(fields, k)
	}
	return len(fields) == 0
}

const dvcKeyNames = "operation_id delivery_id origin fp"

func dvcShape(kind byte, raw []byte) bool {
	switch kind {
	case dHello:
		var h struct {
			Limits json.RawMessage `json:"limits"`
		}
		return dvcFields(raw, "minor caps required limits tools binding_id principal_id database_id channel session instance attempt resume", "rebind") && json.Unmarshal(raw, &h) == nil && dvcFields(h.Limits, "fragment request result control credit")
	case dBound:
		var b struct {
			Pending json.RawMessage `json:"pending"`
		}
		return dvcFields(raw, "generation binding_id proxy_id", "pending", "details", "debug") && json.Unmarshal(raw, &b) == nil && (b.Pending == nil || dvcFields(b.Pending, dvcKeyNames))
	case dReady, dClose, dClosed:
		return dvcFields(raw, "generation")
	case dPing, dPong:
		return dvcFields(raw, "generation nonce")
	case dResult:
		return dvcFields(raw, "generation digest body "+dvcKeyNames)
	case dState:
		return dvcFields(raw, "generation state "+dvcKeyNames, "digest")
	case dError:
		return dvcFields(raw, "generation code") || dvcFields(raw, "generation code "+dvcKeyNames)
	default:
		return false
	}
}
func dvcDecode(raw []byte, target any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return fmt.Errorf("%w: invalid fields", errDVCProtocol)
	}
	return nil
}
