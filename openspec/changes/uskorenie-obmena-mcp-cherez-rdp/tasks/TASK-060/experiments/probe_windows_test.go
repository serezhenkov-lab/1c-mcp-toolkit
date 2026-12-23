package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Use a go test overlay to compare the original reader and a candidate.
func TestTask060ProbeRotation(t *testing.T) {
	for _, hold := range []bool{false, true} {
		name := "normal"
		if hold {
			name = "open_reader"
		}
		t.Run(name, func(t *testing.T) {
			l, _ := dispatchFixture(t, t.TempDir())
			dir := l.directory
			folder := filepath.Join(filepath.Dir(dir), "presence")
			probe := filepath.Join(folder, "probe.json")
			id := uuid.NewString()
			path := filepath.Join(folder, id+".json")
			now := time.Now()
			var r presenceReader
			r.scan(dir, l.name, now)
			old := r.probe
			put := func(seq int, challenge string) {
				t.Helper()
				if err := publish(path+".ready", object{"version": 1, "channel": l.name,
					"session": filepath.Base(dir), "instance": id, "probe": challenge,
					"seq": seq, "state": "paused", "build": "26.D20.U19"}); err != nil {
					t.Fatal(err)
				}
			}
			put(1, old)
			r.scan(dir, l.name, now.Add(5*time.Second))
			if r.forms[id].Seq != 1 {
				t.Fatal("missing baseline")
			}
			if hold {
				f, err := os.Open(probe)
				if err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				r.scan(dir, l.name, now.Add(10*time.Second))
				t.Logf("rotation took %s, reader cleared=%t", time.Since(start), r.probe == "")
				f.Close()
				p, err := readObject(probe, 4096)
				if err != nil || p["id"] != old {
					t.Fatal("probe was replaced during read", err)
				}
			}
			r.scan(dir, l.name, now.Add(11*time.Second))
			if r.probe == "" || r.probe == old {
				t.Fatal("rotation failed")
			}
			put(2, old)
			r.scan(dir, l.name, now.Add(12*time.Second))
			s, ok := readFormSignal(path)
			_, err := os.Stat(path + ".ready")
			t.Logf("previous retained=%t, ready consumed=%t, published seq=%d", r.previousProbe == old, os.IsNotExist(err), s.Seq)
			if !ok || !os.IsNotExist(err) || s.Seq != 2 || r.forms[id].Seq != 2 {
				t.Error("missed valid late signal")
			}
			put(3, r.probe)
			r.scan(dir, l.name, now.Add(13*time.Second))
			put(4, old)
			r.scan(dir, l.name, now.Add(14*time.Second))
			if r.forms[id].Seq != 3 {
				t.Fatal("invalid recovery or replay")
			}
		})
	}
}
