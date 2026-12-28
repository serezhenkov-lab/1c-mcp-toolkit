package rdpfiles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Simulate loss without a second transport or a live session.
func stopAfterChunk(t *testing.T, pc, server *Store, r Request) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	res, err := pc.Run(ctx, owner, r, wire(t, server, owner), func(res Result) {
		if res.Offset == ChunkSize {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || res.Offset != ChunkSize {
		t.Fatalf("break: %+v %v", res, err)
	}
}

func request(op string) Request {
	return Request{Op: op, ID: "stable", Source: "Данные.xml", Target: "Копия.xml"}
}

func TestResume(t *testing.T) {
	for _, op := range []string{"upload", "download"} {
		t.Run(op, func(t *testing.T) {
			a, b := folders(t), folders(t)
			pc, server := mustOpen(t, a), mustOpen(t, b)
			src, dst := a.Send, b.Receive
			if op == "download" {
				src, dst = b.Send, a.Receive
			}
			r := request(op)
			data := bytes.Repeat([]byte{22}, 2*ChunkSize+73)
			path := file(t, src, r.Source, data)
			stopAfterChunk(t, pc, server, r)
			noFile(t, filepath.Join(dst, r.Target))
			pc.Close()
			server.Close()
			pc, server = mustOpen(t, a), mustOpen(t, b)
			for _, other := range []string{"different-owner", "other-pair"} {
				_, err := pc.Run(t.Context(), other, r, wire(t, server, other), nil)
				if err != ErrConflict {
					t.Fatalf("resumed foreign job: %v", err)
				}
			}
			changed := r
			changed.Target = "Другая.xml"
			if _, err := pc.Run(t.Context(), owner, changed, wire(t, server, owner), nil); err != ErrConflict {
				t.Fatalf("changed recipient: %v", err)
			}
			changed = r
			changed.ID = "new"
			if _, err := pc.Run(t.Context(), owner, changed, wire(t, server, owner), nil); err != ErrConflict {
				t.Fatalf("changed job: %v", err)
			}
			var sent int
			var offsets []int64
			call := wire(t, server, owner)
			res, err := pc.Run(t.Context(), owner, r, func(ctx context.Context, b json.RawMessage) (json.RawMessage, error) {
				var m message
				if decode(b, &m) != nil {
					t.Fatal("request")
				}
				out, err := call(ctx, b)
				var ans reply
				if decode(out, &ans) != nil {
					t.Fatal("reply")
				}
				sent += len(m.Data) + len(ans.Data)
				return out, err
			}, func(res Result) { offsets = append(offsets, res.Offset) })
			if err != nil || res.More || len(offsets) != 3 || offsets[0] != ChunkSize || sent != len(data)-ChunkSize {
				t.Fatalf("resume: %d bytes %v, %v", sent, offsets, err)
			}
			checkFile(t, path, data)
			checkFile(t, filepath.Join(dst, r.Target), data)
		})
	}
}

func TestStopChangedSourceOrPrefix(t *testing.T) {
	for _, mode := range []string{"source", "same_contents", "prefix", "draft_identity"} {
		t.Run(mode, func(t *testing.T) {
			pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
			r := request("upload")
			data := bytes.Repeat([]byte{9}, ChunkSize+3)
			path := file(t, pc.cfg.Send, r.Source, data)
			stopAfterChunk(t, pc, server, r)
			expected := ErrChanged
			switch mode {
			case "source":
				data[len(data)-1]++
				file(t, pc.cfg.Send, r.Source, data)
			case "same_contents":
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				file(t, pc.cfg.Send, r.Source, data)
			default:
				expected = ErrIntegrity
				name := digest([2]string{owner, r.ID}) + ".part"
				temp := filepath.Join(server.state.path, name)
				damaged := bytes.Clone(data[:ChunkSize])
				if mode == "draft_identity" {
					if err := os.Rename(temp, temp+".old"); err != nil {
						t.Fatal(err)
					}
				} else {
					damaged[17]++
				}
				file(t, server.state.path, name, damaged)
			}
			if _, err := pc.Run(t.Context(), owner, r, wire(t, server, owner), nil); err != expected {
				t.Fatalf("unsafe resume: %v", err)
			}
			noFile(t, filepath.Join(server.cfg.Receive, r.Target))
			checkFile(t, path, data)
		})
	}
}

func TestLostReceipt(t *testing.T) {
	pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
	r := request("upload")
	data := []byte("результат")
	file(t, pc.cfg.Send, r.Source, data)
	call := wire(t, server, owner)
	_, err := pc.Run(t.Context(), owner, r, func(ctx context.Context, b json.RawMessage) (json.RawMessage, error) {
		_, final, err := Inspect(b)
		if err != nil {
			t.Fatal(err)
		}
		out, err := call(ctx, b)
		if final {
			return nil, errors.New("broken C:\\sensitive\\profile")
		}
		return out, err
	}, nil)
	if err != ErrInterrupted {
		t.Fatalf("error leaks: %v", err)
	}
	target := filepath.Join(server.cfg.Receive, r.Target)
	checkFile(t, target, data)
	before, _ := os.Stat(target)
	state := server.state.path
	cfg := server.cfg
	server.Close()
	name := digest([2]string{owner, r.ID}) + ".job"
	receipt, err := os.ReadFile(filepath.Join(state, name))
	if err != nil || receipt[len(receipt)-1] != published {
		t.Fatal("no publication receipt")
	}
	for _, secret := range []string{string(data), r.ID, owner, r.Source, r.Target, cfg.Receive} {
		if strings.Contains(string(receipt), secret) {
			t.Fatal("receipt leak")
		}
	}
	// A crash between rename and the final one-byte journal append.
	file(t, state, name, receipt[:len(receipt)-1])
	server = mustOpen(t, cfg)
	for i := 0; i < 2; i++ {
		calls := 0
		call = wire(t, server, owner)
		_, err = pc.Run(t.Context(), owner, r, func(ctx context.Context, b json.RawMessage) (json.RawMessage, error) {
			calls++
			return call(ctx, b)
		}, nil)
		after, _ := os.Stat(target)
		if err != nil || calls != 1 || !os.SameFile(before, after) {
			t.Fatalf("second publication: %v, %d", err, calls)
		}
		server.Close()
		server = mustOpen(t, cfg)
	}
	if err := os.Rename(target, target+".old"); err != nil {
		t.Fatal(err)
	}
	_, err = pc.Run(t.Context(), owner, r, wire(t, server, owner), nil)
	if err != ErrUnknown {
		t.Fatalf("lost published file: %v", err)
	}
	noFile(t, target)
}

func TestNameRaceAndBadSum(t *testing.T) {
	for _, mode := range []string{"occupied", "race", "checksum", "offset", "chunk", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
			r := request("upload")
			data := []byte("исходный файл")
			old := []byte("занято")
			source := file(t, pc.cfg.Send, r.Source, data)
			target := filepath.Join(server.cfg.Receive, r.Target)
			if mode == "occupied" {
				file(t, server.cfg.Receive, r.Target, old)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, err := pc.Run(ctx, owner, r, func(ctx context.Context, b json.RawMessage) (json.RawMessage, error) {
				var m message
				if decode(b, &m) != nil {
					t.Fatal("decode")
				}
				switch mode {
				case "race":
					if m.Step == "commit" {
						file(t, server.cfg.Receive, r.Target, old)
					}
				case "checksum":
					m.File.SHA256 = checksum([]byte("other"))
				case "chunk":
					if m.Step == "put" {
						m.Data[0]++
					}
				case "offset":
					if m.Step == "put" {
						m.Offset++
					}
				case "cancel":
					if m.Step == "commit" {
						cancel()
					}
				}
				b, _ = json.Marshal(m)
				return server.Handle(ctx, owner, b)
			}, nil)
			switch mode {
			case "occupied", "race":
				if err != ErrExists {
					t.Fatalf("occupied: %v", err)
				}
				checkFile(t, target, old)
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel: %v", err)
				}
				noFile(t, target)
			default:
				if err != ErrIntegrity && err != ErrProtocol {
					t.Fatalf("corruption accepted: %v", err)
				}
				noFile(t, target)
			}
			checkFile(t, source, data)
		})
	}
}

func TestQuotasAndCleanup(t *testing.T) {
	pc := mustOpen(t, folders(t))
	cfg := folders(t)
	cfg.MaxFileBytes = 2 * ChunkSize
	cfg.MaxTempBytes = ChunkSize + 1
	server := mustOpen(t, cfg)
	r := request("upload")
	data := bytes.Repeat([]byte{1}, ChunkSize+1)
	src := file(t, pc.cfg.Send, r.Source, data)
	run := func(r Request) error {
		_, err := pc.Run(t.Context(), owner, r, wire(t, server, owner), nil)
		return err
	}
	server.free = func() (uint64, error) { return 0, nil }
	if err := run(r); err != ErrSpace || len(server.records) != 0 {
		t.Fatalf("free space: %v", err)
	}
	calls := 0
	server.free = func() (uint64, error) {
		calls++
		if calls >= 3 {
			return 0, nil
		}
		return 1 << 30, nil
	}
	if err := run(r); err != ErrSpace {
		t.Fatalf("low disk: %v", err)
	}
	noFile(t, filepath.Join(server.cfg.Receive, r.Target))
	checkFile(t, src, data)
	server.free = server.state.freeBytes
	other := r
	other.ID, other.Target = "other", "2.xml"
	if err := run(other); err != ErrQuota {
		t.Fatalf("temp quota: %v", err)
	}
	other.Source = "large.xml"
	file(t, pc.cfg.Send, other.Source, bytes.Repeat([]byte{7}, 2*ChunkSize+1))
	if err := run(other); err != ErrQuota {
		t.Fatalf("file quota: %v", err)
	}
	server.prune(time.Now().Add(server.cfg.TempTTL + time.Minute))
	name := digest([2]string{owner, r.ID})
	noFile(t, filepath.Join(server.state.path, name+".part"))
	if err := run(r); err != ErrConflict {
		t.Fatalf("expired: %v", err)
	}
	other.Source = r.Source
	if err := run(other); err != nil {
		t.Fatalf("temp not reclaimed: %v", err)
	}
}

func TestConcurrentName(t *testing.T) {
	pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, name := range []string{"a.xml", "b.xml"} {
		r := request("upload")
		r.ID, r.Source = name, name
		file(t, pc.cfg.Send, r.Source, []byte(name))
		wg.Go(func() {
			_, err := pc.Run(t.Context(), owner, r, wire(t, server, owner), nil)
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	wins := 0
	for err := range errs {
		if err == nil {
			wins++
			continue
		}
		if err != ErrConflict && err != ErrExists {
			t.Fatal(err)
		}
	}
	if wins != 1 {
		t.Fatalf("successful claims: %d", wins)
	}
}

func TestReceiptLimitPreservesExistingTransfer(t *testing.T) {
	pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
	// Simulate full history in memory, then exercise the last active receipt
	// through real storage and the same wire format used by the receiver.
	for i := 0; i < maxRecords-1; i++ {
		server.records[digest(i)] = record{state: published}
	}
	r := request("upload")
	data := bytes.Repeat([]byte{7}, ChunkSize+3)
	src := file(t, pc.cfg.Send, r.Source, data)
	stopAfterChunk(t, pc, server, r)
	if len(server.records) != maxRecords {
		t.Fatal("last slot not used")
	}
	other := r
	other.ID, other.Target = "fresh", "new.xml"
	run := func(r Request) (Result, error) {
		return pc.Run(t.Context(), owner, r, wire(t, server, owner), nil)
	}
	if _, err := run(other); err != ErrQuota {
		t.Fatalf("new receipt accepted: %v", err)
	}
	noFile(t, filepath.Join(server.cfg.Receive, other.Target))
	for range 2 {
		result, err := run(r)
		if err != nil || result.SHA256 != checksum(data) || result.More {
			t.Fatalf("resume or replay blocked: %v", err)
		}
	}
	if _, err := run(other); err != ErrQuota {
		t.Fatalf("published receipt disappeared: %v", err)
	}
	page, err := run(Request{Op: "list", Root: "receive"})
	if err != nil || len(page.Files) != 1 || page.Files[0].Name != r.Target {
		t.Fatal("read-only access failed at capacity", err)
	}
	checkFile(t, src, data)
	checkFile(t, filepath.Join(server.cfg.Receive, r.Target), data)
}
