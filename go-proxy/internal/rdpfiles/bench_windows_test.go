package rdpfiles

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

// Local measurement for TASK-102. No network, RDP or 1C session is involved.
// Exclude setup and prefix transfer; measure only the resumed operation.
// Run with -bench '^BenchmarkResume$' -benchtime=1x -count=3.
func BenchmarkResume(b *testing.B) {
	for _, op := range []string{"upload", "download"} {
		b.Run(op, func(b *testing.B) { benchmarkDirection(b, op) })
	}
}

func benchmarkDirection(b *testing.B, op string) {
	pc, server := mustOpen(b, folders(b)), mustOpen(b, folders(b))
	sender, receiver := pc, server
	if op == "download" {
		sender, receiver = server, pc
	}
	const size = 4 << 20
	const probes = size / ChunkSize
	data := bytes.Repeat([]byte{'a'}, size)
	copy(data, "<sample>")
	copy(data[len(data)-len("</sample>"):], "</sample>")
	sha := checksum(data)
	source := file(b, sender.cfg.Send, "Проба.xml", data)
	file(b, server.cfg.Logs, "status.log", []byte("OK"))
	call := wire(b, server, owner)
	read := Request{Op: "read", Root: "logs", Source: "status.log"}
	control := func() time.Duration {
		start := time.Now()
		v, err := pc.Run(b.Context(), owner, read, call, nil)
		elapsed := time.Since(start)
		if err != nil || v.Text != "OK" || v.More {
			b.Fatal("bad control reply", err)
		}
		return elapsed
	}

	var heapGrowth uint64
	var resent, sent int64
	idle := make([]time.Duration, 0, b.N*probes)
	active := make([]time.Duration, 0, b.N*probes)
	b.SetBytes(size - ChunkSize)
	b.ReportAllocs()
	b.StopTimer()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := Request{Op: op, ID: fmt.Sprint(i), Source: "Проба.xml", Target: fmt.Sprintf("Копия%d.xml", i)}
		for range probes {
			idle = append(idle, control())
		}
		ctx, cancel := context.WithCancel(b.Context())
		before, err := pc.Run(ctx, owner, r, call, func(v Result) {
			if v.Offset == ChunkSize {
				cancel()
			}
		})
		cancel()
		if err != context.Canceled || before.Offset != ChunkSize {
			b.Fatal("interruption", err, before.Offset)
		}
		dest := filepath.Join(receiver.cfg.Receive, r.Target)
		noFile(b, dest)

		runtime.GC()
		var baseline runtime.MemStats
		runtime.ReadMemStats(&baseline)
		next := int64(ChunkSize)
		b.StartTimer()
		res, err := pc.Run(b.Context(), owner, r, func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
			var m message
			if decode(raw, &m) != nil {
				b.Fatal("invalid request")
			}
			out, err := call(ctx, raw)
			if err != nil {
				return nil, err
			}
			n := len(m.Data)
			if m.Step == "get" {
				var block reply
				if decode(out, &block) != nil {
					b.Fatal("invalid reply")
				}
				n = len(block.Data)
			}
			if n > 0 {
				sent += int64(n)
				if m.Offset < next {
					resent += min(int64(n), next-m.Offset)
				}
				next = max(next, m.Offset+int64(n))
			}
			return out, nil
		}, func(v Result) {
			if v.Offset != next {
				b.Fatalf("acknowledged %d, expected %d", v.Offset, next)
			}
			active = append(active, control())
			var sample runtime.MemStats
			runtime.ReadMemStats(&sample)
			if sample.HeapAlloc > baseline.HeapAlloc {
				heapGrowth = max(heapGrowth, sample.HeapAlloc-baseline.HeapAlloc)
			}
		})
		b.StopTimer()
		if err != nil || res.More || res.Offset != size || res.SHA256 != sha {
			b.Fatal("invalid result", err, res)
		}
		checkFile(b, source, data)
		checkFile(b, dest, data)
	}
	if resent != 0 || sent != int64(b.N)*(size-ChunkSize) || len(active) != len(idle) {
		b.Fatal("unexpected progress", resent, sent, len(active))
	}
	for label, samples := range map[string][]time.Duration{"idle": idle, "active": active} {
		slices.Sort(samples)
		b.ReportMetric(float64(samples[(len(samples)*95-1)/100].Microseconds()), label+"-p95-us")
		b.ReportMetric(float64(samples[len(samples)-1].Microseconds()), label+"-max-us")
	}
	b.ReportMetric(float64(sent)/float64(b.N), "file-B/op")
	b.ReportMetric(float64(resent)/float64(b.N), "resent-B/op")
	b.ReportMetric(float64(heapGrowth), "sampled-heap-increase-B")
}
