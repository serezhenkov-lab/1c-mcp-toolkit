package rdpfiles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func folders(t testing.TB) Config {
	t.Helper()
	base := t.TempDir()
	dir := func(name string) string {
		p := filepath.Join(base, name)
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return Config{Send: dir("исходящие"), Receive: dir("приём"), Logs: dir("журналы")}
}

func mustOpen(t testing.TB, c Config) *Store {
	t.Helper()
	s, err := Open(c)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func file(t testing.TB, dir, leaf string, b []byte) string {
	t.Helper()
	path := filepath.Join(dir, leaf)
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkFile(t testing.TB, path string, b []byte) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(b, data) {
		t.Fatalf("bytes differ: %d / %d, %v", len(data), len(b), err)
	}
}

func noFile(t testing.TB, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected result file: %v", err)
	}
}

const owner = "pair:principal"

func wire(t testing.TB, server *Store, user string) Call {
	t.Helper()
	return func(ctx context.Context, b json.RawMessage) (json.RawMessage, error) {
		if len(b) > wireLimit {
			t.Fatal("oversized request")
		}
		if _, err := Operation(b); err != nil {
			t.Fatalf("bad op: %v", err)
		}
		out, err := server.Handle(ctx, user, b)
		if len(out) > wireLimit {
			t.Fatal("oversized reply")
		}
		return out, err
	}
}

func TestRoundtrip(t *testing.T) {
	pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
	for _, op := range []string{"upload", "download"} {
		sender, receiver, ext := pc, server, ".epf"
		if op == "download" {
			sender, receiver, ext = server, pc, ".xml"
		}
		for _, n := range []int{0, ChunkSize - 1, ChunkSize, ChunkSize + 1, 4<<20 + 11} {
			id := fmt.Sprintf("%s%d", op, n)
			r := Request{Op: op, ID: id, Source: "Выгрузка 1С" + id + ext, Target: "Отчёт" + id + ext}
			data := bytes.Repeat([]byte{0xab}, n)
			src := file(t, sender.cfg.Send, r.Source, data)
			var offsets []int64
			res, err := pc.Run(t.Context(), owner, r, wire(t, server, owner), func(res Result) {
				offsets = append(offsets, res.Offset)
			})
			if err != nil {
				t.Fatalf("%v %d %v after %v", op, n, err, offsets)
			}
			if res.Size != int64(n) || res.Offset != res.Size || res.More || res.SHA256 != checksum(data) || res.Text != "" || len(res.Files) > 0 || res.Target != r.Target {
				t.Fatalf("bad result: %+v", res)
			}
			if len(offsets) != 1+(n+ChunkSize-1)/ChunkSize {
				t.Fatalf("bad progress: %v", offsets)
			}
			checkFile(t, src, data)
			checkFile(t, filepath.Join(receiver.cfg.Receive, r.Target), data)
			view, _ := json.Marshal(res)
			if strings.Contains(string(view), "q6ur") {
				t.Fatal("file body in result")
			}
		}
	}
}
