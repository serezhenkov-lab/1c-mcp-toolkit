package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdpproject"
)

// From the Toolkit root, set TOOLKIT_HARNESS_SKILLS to the trusted Harness
// external/skills/cc1c-codex/.codex/skills directory and run
// go -C go-proxy test -count=1 -v ./testdata/embedded_stand
func TestHarnessDesignerArguments(t *testing.T) {
	skills := os.Getenv("TOOLKIT_HARNESS_SKILLS")
	if skills == "" {
		t.Skip("set TOOLKIT_HARNESS_SKILLS to test the local Harness checkout")
	}
	if !filepath.IsAbs(skills) {
		t.Fatal("expected absolute skills directory")
	}
	probe, err := filepath.Abs("harness_args.py")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "File DB")
	bin := func(version string) string { return filepath.Join(dir, version, "bin") }
	const rootVersion, dbVersion = "8.3.27.1", "8.3.27.2"
	project := map[string]any{
		"default": "build", "v8path": bin(rootVersion),
		"databases": []map[string]any{
			// A legacy record without toolkit or password.
			{"id": "build", "type": "file", "path": path, "user": "Fixture Builder"},
			{"id": "qa", "type": "server", "server": "fixture.invalid", "ref": "sample",
				"user": "Fixture Tester", "password": "dummy +%", "v8path": bin(dbVersion),
				"aliases": []string{"pilot"}, "branches": []string{"test/*"},
				"toolkit": map[string]any{"mode": "embedded", "port": 8001}},
		},
	}
	data, err := json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{
		filepath.Join(dir, ".v8-project.json"):      data,
		filepath.Join(path, "1Cv8.1CD"):             nil,
		filepath.Join(bin(rootVersion), "1cv8.exe"): nil,
		filepath.Join(bin(dbVersion), "1cv8.exe"):   nil,
		filepath.Join(dir, "Fixture.xml"):           []byte("<Fixture/>"),
	} {
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	r, err := rdpproject.Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	catalog := rdplaunch.Catalog{
		Databases: []rdplaunch.Database{
			{ID: "file", Target: rdplaunch.Target("file", path, "", "")},
			{ID: "server", Target: rdplaunch.Target("server", "", "fixture.invalid", "sample")},
		},
		Platforms: []rdplaunch.Platform{{Version: rootVersion, Client: "1cv8"}, {Version: dbVersion, Client: "1cv8"}},
	}
	for _, tc := range []struct{ ext, selector, branch, version, wantID, wantVersion string }{
		{"epf", "", "", "", "file", rootVersion},
		{"cfe", "PILOT", "", "", "server", dbVersion},
		{"erf", "", "test/report", "", "server", dbVersion},
		{"cfe", "build", "test/report", dbVersion, "file", dbVersion},
	} {
		t.Run(tc.ext+"_"+tc.wantID, func(t *testing.T) {
			s := rdpproject.Selection{Local: true, Mode: "designer", Database: tc.selector, Branch: tc.branch, Version: tc.version}
			q, _, err := r.Resolve(s, catalog)
			if err != nil || q.ID != tc.wantID || q.Version != tc.wantVersion || q.Auth != "password" || q.Toolkit != "" {
				t.Fatal("unexpected Designer selection", err)
			}
			db, err := r.Select(s.Database, s.Branch)
			if err != nil {
				t.Fatal(err)
			}
			// Harness expects explicit connection and login parameters. Its own
			// resolver looks up the platform by address unless -V8Path is set.
			args := []string{"-UserName", q.User}
			if q.Password != "" {
				args = append(args, "-Password", q.Password)
			}
			if db.Type == "file" {
				args = append(args, "-InfoBasePath", db.Path)
			} else {
				args = append(args, "-InfoBaseServer", db.Server, "-InfoBaseRef", db.Ref)
			}
			if s.Version != "" {
				args = append(args, "-V8Path", bin(s.Version))
			}
			payload, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "python", "-I", "-B", probe, skills, tc.ext, tc.wantID, tc.wantVersion)
			cmd.Dir, cmd.Stdin = dir, bytes.NewReader(payload)
			if err := cmd.Run(); err != nil {
				t.Fatal("Harness argument probe (2: fixture, 3: command mismatch, 4: no command)", err)
			}
		})
	}
}
