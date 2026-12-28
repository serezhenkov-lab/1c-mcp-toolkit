// Test adapter for session_stand.py. Only ever open the file created here.
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdpproject"
)

func main() {
	if len(os.Args) != 4 || !regexp.MustCompile("^catalog-session-[a-z0-9_]+$").MatchString(os.Args[1]) {
		os.Exit(2)
	}
	dir, err := filepath.Abs(filepath.Join("..", ".local", os.Args[1]))
	real, pathErr := filepath.EvalSymlinks(dir)
	port, portErr := strconv.Atoi(os.Args[2])
	if err != nil || pathErr != nil || dir != real || portErr != nil || port < 1 || port > 65535 {
		os.Exit(2)
	}
	bin := os.Args[3]
	version := filepath.Base(filepath.Dir(bin))
	db := filepath.Join(dir, "qa1")
	project := map[string]any{
		"default": "build", "v8path": bin,
		"databases": []map[string]any{
			{"id": "build", "name": "Build", "type": "file", "path": filepath.Join(dir, "qa2"), "user": "MVPTester"},
			{"id": "qa", "name": "Test", "aliases": []string{"pilot"}, "type": "file", "path": db, "user": "MVPTester",
				"toolkit": map[string]any{"mode": "embedded", "port": port}},
		},
	}
	f, err := os.OpenFile(filepath.Join(dir, ".v8-project.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(2)
	}
	err = json.NewEncoder(f).Encode(project)
	if f.Close() != nil || err != nil {
		os.Exit(2)
	}
	r, err := rdpproject.Read(dir)
	if err != nil {
		os.Exit(2)
	}
	build, err := r.Select("", "")
	if err != nil || build.ID != "build" || build.User != "MVPTester" ||
		build.Path != filepath.Join(dir, "qa2") || build.Password != "" {
		os.Exit(2)
	}
	catalog := rdplaunch.Catalog{
		Databases: []rdplaunch.Database{{ID: "test", Target: rdplaunch.Target("file", db, "", "")}},
		Platforms: []rdplaunch.Platform{{Version: version, Client: "1cv8c"}},
	}
	selection := rdpproject.Selection{Database: "pilot", Client: "1cv8c", Local: true, Ensure: true}
	req, _, err := r.Resolve(selection, catalog)
	if err != nil || req.ID != "test" || req.User != "MVPTester" || req.Auth != "password" || req.Password != "" ||
		req.Port != port || req.Toolkit != "embedded" || req.Client != "1cv8c" || req.Version != version {
		os.Exit(2)
	}
	// No record or login values beyond the pinned test account leave this process.
	if json.NewEncoder(os.Stdout).Encode(map[string]any{
		"mode": req.Toolkit, "port": req.Port, "user": req.User, "auth": req.Auth,
		"build": build.Path, "builder": build.User, "bin": r.V8Path,
	}) != nil {
		os.Exit(2)
	}
}
