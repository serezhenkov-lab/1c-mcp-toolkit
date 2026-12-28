package resumemeter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"toolkit-proxy/internal/rdpfiles"
)

func TestProbe(t *testing.T) {
	for _, op := range []string{"upload", "download"} {
		t.Run(op, func(t *testing.T) {
			pcdir, termdir := t.TempDir(), t.TempDir()
			var local, remote *rdpfiles.Store
			var err error
			pcCfg := rdpfiles.Config{Send: pcdir, Receive: t.TempDir()}
			termCfg := rdpfiles.Config{Send: termdir, Receive: t.TempDir()}
			local, err = rdpfiles.Open(pcCfg)
			if err != nil {
				t.Fatal(err)
			}
			defer local.Close()
			remote, err = rdpfiles.Open(termCfg)
			if err != nil {
				t.Fatal(err)
			}
			defer remote.Close()
			const owner = "test"
			src, dst := pcCfg.Send, termCfg.Receive
			if op == "download" {
				src, dst = termCfg.Send, pcCfg.Receive
			}
			data := bytes.Repeat([]byte{42}, SampleSize)
			if err = os.WriteFile(filepath.Join(src, "probe.xml"), data, 0600); err != nil {
				t.Fatal(err)
			}
			meter := &Meter{out: termdir, sum: fmt.Sprintf("%x", sha256.Sum256(data))}
			cuts := 0
			call := func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
				return meter.Handle(ctx, owner, raw, remote, func() error { cuts++; return nil })
			}
			req := rdpfiles.Request{ID: "test0123456789", Op: op, Source: "probe.xml", Target: "Meter6-0123456789.xml"}
			bad := req
			bad.Target = "other.xml"
			if _, err = local.Run(t.Context(), owner, bad, call, nil); err == nil || cuts != 0 {
				t.Fatal("unexpected target")
			}
			before, err := local.Run(t.Context(), owner, req, call, nil)
			expected := int64(boundary)
			if op == "upload" {
				expected -= rdpfiles.ChunkSize
			}
			if err != rdpfiles.ErrInterrupted || cuts != 1 || before.Offset != expected {
				t.Fatal("cut", before.Offset, cuts, err)
			}
			if _, err := os.Stat(filepath.Join(dst, req.Target)); !os.IsNotExist(err) {
				t.Fatal("premature publication")
			}
			after, err := local.Run(t.Context(), owner, req, call, nil)
			if err != nil || after.Offset != SampleSize || after.SHA256 != meter.sum || cuts != 1 {
				t.Fatal("resume", after.Offset, err)
			}
			receipt := rdpfiles.Request{ID: "test9876543210", Op: "download", Source: "meter-" + op + ".xml", Target: "Receipt6-9876543210.xml"}
			if _, err := local.Run(t.Context(), owner, receipt, call, nil); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(filepath.Join(pcCfg.Receive, receipt.Target))
			var got trace
			if err != nil || xml.Unmarshal(b, &got) != nil || got.Direction != op || got.Cut != boundary || len(got.Blocks) != 9 || bytes.Contains(b, []byte(req.ID)) {
				t.Fatal("report", err)
			}
			for i, part := range got.Blocks {
				if part.Offset != int64(i*rdpfiles.ChunkSize) || part.Bytes != min(rdpfiles.ChunkSize, SampleSize-i*rdpfiles.ChunkSize) || part.After != (i >= 2) {
					t.Fatal(i, part)
				}
			}
		})
	}
}
