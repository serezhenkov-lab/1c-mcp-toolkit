package rdpproject

import (
	"os"
	"path/filepath"
	"testing"

	"toolkit-proxy/internal/rdplaunch"
)

func TestHarnessSelectionBoundaries(t *testing.T) {
	r, c := testProjects(t)
	r.Default = "other"
	s := Selection{Terminal: "lab", Registration: "rdp"}
	if q, _, e := r.Resolve(s, c); e != ErrChoose || q != (rdplaunch.Request{}) {
		t.Error("registration silently used one of two accounts")
	}
	s.Database = "other"
	r.Databases[2].V8Path = `D:\1C\8.3.27.20\bin\1cv8.exe`
	q, _, e := r.Resolve(s, c)
	if e != nil || q.User != "Other" || q.Version != "8.3.27.20" {
		t.Error("per-base executable", e)
	}
	s.Version = "8.3.27.9"
	q, _, e = r.Resolve(s, c)
	if e != nil || q.Version != "8.3.27.9" {
		t.Error("explicit version", e)
	}
	s.Version = ""
	r.Databases[2].V8Path = ""
	r.V8Path = ""
	c.Platforms = append([]rdplaunch.Platform{c.Platforms[0]}, c.Platforms...)
	q, _, e = r.Resolve(s, c)
	if e != nil || q.Version != "8.3.27.20" {
		t.Error("duplicate older version affected unique newest version", e)
	}
	c.Platforms = append(c.Platforms, c.Platforms[2])
	if _, _, e = r.Resolve(s, c); e != ErrPlatform {
		t.Error("ambiguous newest version")
	}
}

func TestHarnessRelativeLocalOnly(t *testing.T) {
	dir := t.TempDir()
	data := []byte(`{"default":"legacy","databases":[{"id":"legacy","type":"file","path":"db"}]}`)
	if err := os.WriteFile(filepath.Join(dir, ".v8-project.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	r, e := Read(dir)
	if e != nil {
		t.Fatal(e)
	}
	target := rdplaunch.Target("file", filepath.Join(dir, "db"), "", "")
	c := rdplaunch.Catalog{Databases: []rdplaunch.Database{{ID: "test", Target: target}}, Platforms: []rdplaunch.Platform{{Version: "8.5.1.1", Client: "1cv8"}}}
	if q, _, e := r.Resolve(Selection{Local: true}, c); e != nil || q.Target != target {
		t.Error("local relative path", e)
	}
	if _, _, e := r.Resolve(Selection{Terminal: "lab"}, c); e != ErrMismatch {
		t.Error("resolved PC path on terminal")
	}
}
