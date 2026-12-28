// Package rdpdesktop owns the Windows session UI and the terminal DVC endpoint.
package rdpdesktop

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"toolkit-proxy/internal/rdpenv"
)

var (
	wts          = windows.NewLazySystemDLL("wtsapi32.dll")
	openChannel  = wts.NewProc("WTSVirtualChannelOpenEx")
	queryChannel = wts.NewProc("WTSVirtualChannelQuery")
	closeChannel = wts.NewProc("WTSVirtualChannelClose")
	opening      = make(chan struct{}, 1)
)

// Dial opens a new DVC only in the calling session. The caller owns a successful
// connection. Context cancellation after Dial returns does not close it.
func Dial(ctx context.Context) (net.Conn, error) {
	return dial(ctx, openCurrentChannel)
}

func dial(ctx context.Context, open func() (net.Conn, error)) (net.Conn, error) {
	// OpenEx is synchronous. Bound outstanding native calls even when the OS
	// has not returned from a previous, cancelled connection attempt.
	select {
	case opening <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-opening
		return nil, err
	}
	type result struct {
		conn net.Conn
		err  error
	}
	done := make(chan result)
	go func() {
		defer func() { <-opening }()
		if ctx.Err() != nil {
			return
		}
		c, err := open()
		select {
		case done <- result{c, err}:
		case <-ctx.Done():
			if c != nil {
				c.Close()
			}
		}
	}()
	select {
	case r := <-done:
		if err := ctx.Err(); err != nil {
			if r.conn != nil {
				r.conn.Close()
			}
			return nil, err
		}
		return r.conn, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func openCurrentChannel() (net.Conn, error) {
	const (
		currentSession    = 0xffffffff
		dynamic           = 1
		virtualFileHandle = 1
	)
	name, _ := windows.BytePtrFromString(rdpenv.Channel)
	ch, _, err := openChannel.Call(currentSession, uintptr(unsafe.Pointer(name)), dynamic)
	if ch == 0 {
		return nil, os.NewSyscallError("WTSVirtualChannelOpenEx", err)
	}
	// WTS owns the file handle, including on every error path below.
	release := func() error {
		if ok, _, e := closeChannel.Call(ch); ok == 0 {
			return os.NewSyscallError("WTSVirtualChannelClose", e)
		}
		return nil
	}
	var h *windows.Handle
	var size uint32
	ok, _, err := queryChannel.Call(ch, virtualFileHandle, uintptr(unsafe.Pointer(&h)), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		release()
		return nil, os.NewSyscallError("WTSVirtualChannelQuery", err)
	}
	if h != nil {
		defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(h)))
	}
	if h == nil || uintptr(size) != unsafe.Sizeof(*h) || *h == 0 || *h == windows.InvalidHandle {
		release()
		return nil, windows.ERROR_INVALID_HANDLE
	}
	return newConn(*h, release)
}

const (
	headerSize = 8    // CHANNEL_PDU_HEADER
	maxPayload = 1500 // one IWTSVirtualChannel::Write in MCPRdpPlugin
)

type direction struct {
	sync.Mutex        // serialize callers in this direction, including buffered bytes
	finished, changed windows.Handle
	deadline          time.Time // guarded by conn.mu
}

type conn struct {
	file           windows.Handle
	release        func() error
	reader, writer direction
	mu             sync.Mutex
	closed         bool
	packet         [headerSize + 1600]byte // CHANNEL_PDU_LENGTH
	unread         []byte
}

func newConn(file windows.Handle, release func() error) (net.Conn, error) {
	c := &conn{file: file, release: release}
	for _, d := range []*direction{&c.reader, &c.writer} {
		var err error
		// OVERLAPPED needs a manual reset event. A deadline change needs
		// only a single wakeup, since the current value is read under mu.
		d.finished, err = windows.CreateEvent(nil, 1, 0, nil)
		if err == nil {
			d.changed, err = windows.CreateEvent(nil, 0, 0, nil)
		}
		if err != nil {
			c.Close()
			return nil, err
		}
	}
	return c, nil
}

type address string

func (address) Network() string    { return "rdp-dvc" }
func (a address) String() string   { return string(a) }
func (*conn) LocalAddr() net.Addr  { return address("current-session") }
func (*conn) RemoteAddr() net.Addr { return address(rdpenv.Channel) }

func (c *conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return net.ErrClosed
	}
	c.closed = true
	for _, d := range []*direction{&c.reader, &c.writer} {
		if d.changed != 0 {
			windows.SetEvent(d.changed)
		}
	}
	c.mu.Unlock()
	// Wait for pending OVERLAPPED requests to drain before releasing WTS.
	for _, d := range []*direction{&c.reader, &c.writer} {
		d.Lock()
		if d.finished != 0 {
			windows.CloseHandle(d.finished)
		}
		if d.changed != 0 {
			windows.CloseHandle(d.changed)
		}
		d.Unlock()
	}
	return c.release()
}

func (c *conn) SetDeadline(t time.Time) error      { return c.set(t, &c.reader, &c.writer) }
func (c *conn) SetReadDeadline(t time.Time) error  { return c.set(t, &c.reader) }
func (c *conn) SetWriteDeadline(t time.Time) error { return c.set(t, &c.writer) }

func (c *conn) set(t time.Time, dirs ...*direction) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	for _, d := range dirs {
		d.deadline = t
		if err := windows.SetEvent(d.changed); err != nil {
			return err
		}
	}
	return nil
}

func (c *conn) timeout(d *direction) (uint32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	if d.deadline.IsZero() {
		return windows.INFINITE, nil
	}
	left := time.Until(d.deadline)
	if left <= 0 {
		return 0, os.ErrDeadlineExceeded
	}
	// Round up and reserve INFINITE for a cleared deadline.
	return uint32(min((left-1)/time.Millisecond+1, windows.INFINITE-1)), nil
}

// transfer runs with d locked. No goroutine or callback can outlive an I/O.
func (c *conn) transfer(d *direction, buf []byte) (int, error) {
	if _, err := c.timeout(d); err != nil {
		return 0, err
	}
	if err := windows.ResetEvent(d.finished); err != nil {
		return 0, err
	}
	op := &windows.Overlapped{HEvent: d.finished}
	var pinned runtime.Pinner
	pinned.Pin(op)
	pinned.Pin(&buf[0])
	defer pinned.Unpin()
	var n uint32
	start := windows.ReadFile
	if d == &c.writer {
		start = windows.WriteFile
	}
	err := start(c.file, buf, &n, op)
	if err != windows.ERROR_IO_PENDING {
		return int(n), err
	}

	events := []windows.Handle{d.finished, d.changed}
	for {
		ms, cause := c.timeout(d)
		if cause == nil {
			event, e := windows.WaitForMultipleObjects(events, false, ms)
			if e == nil {
				if event != windows.WAIT_OBJECT_0 {
					continue
				} // timeout or change: recheck
				err = windows.GetOverlappedResult(c.file, op, &n, true)
				return int(n), err
			}
			cause = e
		}
		// A completion racing cancellation can still transfer bytes.
		windows.CancelIoEx(c.file, op)
		err = windows.GetOverlappedResult(c.file, op, &n, true)
		if err == windows.ERROR_OPERATION_ABORTED {
			return 0, cause
		}
		return int(n), err
	}
}

var errFragment = errors.New("rdp-dvc: invalid channel fragment")

func (c *conn) Read(p []byte) (int, error) {
	c.reader.Lock()
	defer c.reader.Unlock()
	if _, err := c.timeout(&c.reader); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(c.unread) == 0 {
		n, err := c.transfer(&c.reader, c.packet[:])
		if err == windows.ERROR_BROKEN_PIPE || err == nil && n == 0 {
			return 0, io.EOF
		}
		if err != nil {
			return 0, err
		}
		// Like MCPHttpTransport, require FIRST|LAST and an exact byte count.
		if n <= headerSize || n > headerSize+maxPayload ||
			binary.LittleEndian.Uint32(c.packet[4:])&3 != 3 ||
			binary.LittleEndian.Uint32(c.packet[:]) != uint32(n-headerSize) {
			return 0, errFragment
		}
		c.unread = c.packet[headerSize:n]
	}
	n := copy(p, c.unread)
	c.unread = c.unread[n:]
	return n, nil
}

func (c *conn) Write(p []byte) (int, error) {
	c.writer.Lock()
	defer c.writer.Unlock()
	if len(p) == 0 {
		_, err := c.timeout(&c.writer)
		return 0, err
	}
	sent := 0
	for sent < len(p) {
		size := min(maxPayload, len(p)-sent)
		n, err := c.transfer(&c.writer, p[sent:sent+size])
		if err != nil {
			return sent, err
		}
		if n <= 0 || n > size {
			return sent, io.ErrShortWrite
		}
		sent += n
	}
	return sent, nil
}
