package rdpdesktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// Emulate the file returned by WTS with an isolated local message pipe.
// The conn end exercises real Windows OVERLAPPED I/O, not an RDP session.
func testChannel(t *testing.T) (*conn, *os.File) {
	t.Helper()
	name := wide(fmt.Sprintf(`\\.\pipe\toolkit-dvc-test-%d-%d`, os.Getpid(), time.Now().UnixNano()))
	h, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE|windows.FILE_FLAG_OVERLAPPED,
		windows.PIPE_REJECT_REMOTE_CLIENTS|windows.PIPE_TYPE_MESSAGE|windows.PIPE_READMODE_MESSAGE, 1, 4096, 4096, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	end, err := newConn(h, func() error { return windows.CloseHandle(h) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { end.Close() })
	other, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
	if err != nil {
		t.Fatal(err)
	}
	mode := uint32(windows.PIPE_READMODE_MESSAGE)
	if err := windows.SetNamedPipeHandleState(other, &mode, nil, nil); err != nil {
		windows.CloseHandle(other)
		t.Fatal(err)
	}
	peer := os.NewFile(uintptr(other), "test-peer")
	t.Cleanup(func() { peer.Close() })
	until := time.Now().Add(5 * time.Second)
	if err := peer.SetDeadline(until); err != nil {
		t.Fatal(err)
	}
	if err := end.SetDeadline(until); err != nil {
		t.Fatal(err)
	}
	return end.(*conn), peer
}

func packet(p []byte) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(len(p)))
	b = binary.LittleEndian.AppendUint32(b, 3)
	return append(b, p...)
}

func TestDVCStream(t *testing.T) {
	c, peer := testChannel(t)
	want := bytes.Repeat([]byte{0, 1, 3}, maxPayload+1)
	if _, err := peer.Write(packet(want[:maxPayload])); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Write(packet(want[maxPayload : maxPayload+1])); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, maxPayload+1)
	if n, err := c.Read(got[:1]); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if _, err := io.ReadFull(c, got[1:]); err != nil || !bytes.Equal(got, want[:len(got)]) {
		t.Fatal("stream", err)
	}
	done := make(chan error, 1)
	go func() {
		n, err := c.Write(want)
		if err == nil && n != len(want) {
			err = io.ErrShortWrite
		}
		done <- err
	}()
	for pos := 0; pos < len(want); {
		n, err := peer.Read(got)
		if err != nil || n != min(maxPayload, len(want)-pos) || !bytes.Equal(got[:n], want[pos:pos+n]) {
			t.Fatal("PDU", n, err)
		}
		pos += n
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	peer.Close()
	if n, err := c.Read(got); n != 0 || err != io.EOF {
		t.Fatal("EOF", n, err)
	}
}

func TestInvalidPDU(t *testing.T) {
	c, peer := testChannel(t)
	p := packet([]byte("x"))
	badLength := bytes.Clone(p)
	badLength[0]++
	for _, bad := range [][]byte{p[:1], packet(nil), badLength, packet(make([]byte, 1501)), {1, 0, 0, 0, 1, 0, 0, 0, 7}} {
		if _, err := peer.Write(bad); err != nil {
			t.Fatal(err)
		}
		if n, err := c.Read(make([]byte, 4)); n != 0 || err != errFragment {
			t.Fatal(n, err)
		}
	}
}

func TestDVCDeadlineAndRecovery(t *testing.T) {
	c, peer := testChannel(t)
	p := make([]byte, 2)
	if err := c.SetReadDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Read(p); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(n, err)
	}
	if n, err := c.Write(p); n != 2 || err != nil {
		t.Fatal("read deadline affected write", n, err)
	}
	if err := c.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Write(packet([]byte("ab"))); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(p[:1]); err != nil {
		t.Fatal(err)
	}
	if err := c.SetDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Read(p); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("buffered read", n, err)
	}
	if n, err := c.Write(p); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("expired write", n, err)
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Read(p[1:]); n != 1 || err != nil || string(p) != "ab" {
		t.Fatal(n, err)
	}
}

func TestDVCInterruptPendingIO(t *testing.T) {
	for _, closeConn := range []bool{false, true} {
		t.Run(fmt.Sprintf("close=%t", closeConn), func(t *testing.T) {
			c, _ := testChannel(t)
			if err := c.SetDeadline(time.Time{}); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 2)
			go func() { _, err := c.Read(make([]byte, 1)); done <- err }()
			go func() { _, err := c.Write(make([]byte, 1<<20)); done <- err }()
			end := time.Now().Add(2 * time.Second)
			for _, d := range []*direction{&c.reader, &c.writer} {
				for d.TryLock() {
					d.Unlock()
					if time.Now().After(end) {
						t.Fatal("operation not started")
					}
					runtime.Gosched()
				}
			}
			for range 10 {
				if err := c.SetDeadline(time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				runtime.Gosched()
			}
			runtime.GC()
			want := os.ErrDeadlineExceeded
			if closeConn {
				want = net.ErrClosed
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				if c.Close() != net.ErrClosed || c.SetDeadline(time.Time{}) != net.ErrClosed {
					t.Fatal("closed connection reused")
				}
			} else if err := c.SetDeadline(time.Now()); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				select {
				case err := <-done:
					if !errors.Is(err, want) {
						t.Fatalf("expected %v, got %v", want, err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("I/O still pending")
				}
			}
		})
	}
}

func TestDialCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	attempt := make(chan error, 1)
	c, peer := net.Pipe()
	defer peer.Close()
	go func() {
		_, err := dial(ctx, func() (net.Conn, error) {
			close(started)
			<-release
			return c, nil
		})
		attempt <- err
	}()
	<-started
	cancel()
	if err := <-attempt; err != context.Canceled {
		t.Fatal(err)
	}
	if _, err := dial(ctx, nil); err != context.Canceled {
		t.Fatal("unexpected second open", err)
	}
	close(release)
	peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal("late connection was not closed", err)
	}
	if _, err := dial(t.Context(), func() (net.Conn, error) { return nil, io.EOF }); err != io.EOF {
		t.Fatal("retry", err)
	}
}
