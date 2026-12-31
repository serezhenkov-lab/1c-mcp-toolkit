package rdplaunch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"toolkit-proxy/internal/rdpenv"
)

// Offline image checks only. No registration, login or client process.
func TestInstalledSignatures(t *testing.T) {
	if os.Getenv("TOOLKIT_TEST_PLATFORMS") != "1" {
		t.Skip("opt in to local 1C image checks")
	}
	images, err := installedPlatforms()
	if err != nil || len(images) == 0 {
		t.Fatal("no verified 1C clients", err)
	}
	for _, image := range images {
		t.Log(image.Client, image.Version)
	}
}

func TestInstalledSelection(t *testing.T) {
	var fromFile Config
	if err := json.Unmarshal([]byte(`{"Installed":true,"installed":true}`), &fromFile); err != nil || fromFile.Installed {
		t.Fatal("runtime selection accepted from policy JSON")
	}
	cfg := Config{Installed: true, Guard: func() bool { return true }}
	root := t.TempDir()
	other := t.TempDir()
	roots := []string{root, other}
	const v = "8.3.27.2"
	const old = "8.3.27.1"
	version := func(path string) string { return filepath.Base(filepath.Dir(filepath.Dir(path))) }
	trusted := true
	list := func() ([]installation, error) {
		return scanInstallations(roots, version, func(string) bool { return trusted })
	}
	var registry string
	db := func() ([]registration, error) { return registrations([]byte(registry)) }
	catalog := func() Catalog {
		t.Helper()
		c, err := discover(cfg, db, list)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(c)
		if strings.Contains(string(b), "1cv8.exe") || strings.Contains(string(b), "fake-server") {
			t.Fatal("raw connection in public metadata")
		}
		return c
	}
	if c := catalog(); len(c.Databases) != 0 || len(c.Platforms) != 0 {
		t.Fatal("empty catalog")
	}
	add := func(dir, ver, body string) string {
		t.Helper()
		bin := filepath.Join(dir, ver, "bin")
		if err := os.MkdirAll(bin, 0700); err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(bin, "1cv8.exe")
		if err := os.WriteFile(exe, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return exe
	}
	add(root, old, "old")
	registry = "[same]\nID=" + testID + "\nConnect=Srvr=\"fake-server\";Ref=\"first\";\n"
	if c := catalog(); len(c.Databases) != 1 || len(c.Platforms) != 1 {
		t.Fatal("first registration")
	}
	path := add(root, v, "new")
	registry += "[same]\nID=5429f245-3d57-4ee3-8fa9-b9756d9cd47f\nConnect=Srvr=\"fake-server\";Ref=\"second\";\n"
	c := catalog()
	if len(c.Databases) == 0 || c.Databases[0].Location == "" {
		t.Fatal("registered address missing for the paired agent")
	}
	if len(c.Databases) != 2 || len(c.Platforms) != 2 || c.Databases[0].Name != c.Databases[1].Name || c.Databases[0].ID == c.Databases[1].ID {
		t.Fatal("refresh or duplicate display name")
	}
	q := Request{ID: c.Databases[0].ID, Target: c.Databases[0].Target, Version: v, Client: "1cv8", Image: c.Platforms[1].Image, Mode: "enterprise", Auth: "interactive"}
	if !validID.MatchString(q.ID) || q.ID == testID || catalog().Databases[0].ID != q.ID {
		t.Fatal("unstable selection or raw registry ID")
	}
	calls := 0
	want := []string{"ENTERPRISE", "/S", "fake-server\\first"}
	l := launcher{registrations: db, version: version, installed: list, spawn: func(exe string, args []string) (*Process, error) {
		calls++
		if exe != path || !slices.Equal(args, want) {
			t.Fatal("wrong executable or arguments")
		}
		return &Process{}, nil
	}}
	start := func(want error) {
		t.Helper()
		before := calls
		p, err := l.start(t.Context(), cfg, q)
		if err != want {
			t.Fatal("unexpected launch result", err, want)
		}
		if want == nil {
			if calls != before+1 {
				t.Fatal("spawn omitted")
			}
			if err = p.Close(); err != nil {
				t.Fatal(err)
			}
		} else if calls != before {
			t.Fatal("spawn after refusal")
		}
	}
	cfg.Guard = nil
	start(ErrDenied)
	cfg.Guard = func() bool { return false }
	start(ErrDenied)
	cfg.Guard = func() bool { return true }
	start(nil)
	q.Mode = "designer"
	want[0] = "DESIGNER"
	start(nil)
	q.User, q.Password, q.Auth = "demo", "sample", "password"
	want = append(want, "/N", "demo", "/P", "sample")
	start(nil)
	q.Mode = "enterprise"
	want[0] = "ENTERPRISE"
	start(nil)
	if fixture := os.Getenv("TOOLKIT_STANDARD_FIXTURE"); fixture != "" {
		// Only write next to a disposable test binary. Do not replace an
		// existing file, even when this test is invoked with go test -c.
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel(os.TempDir(), exe)
		if err != nil || !filepath.IsLocal(rel) || !strings.HasSuffix(exe, ".test.exe") {
			t.Fatal("release fixture requires a temporary Go test binary")
		}
		epf := bundledToolkit(exe).Path
		put := func(content []byte) {
			t.Helper()
			file, err := os.OpenFile(epf, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
			if err != nil {
				t.Fatal(err)
			}
			_, writeErr := file.Write(content)
			if err = file.Close(); err != nil || writeErr != nil {
				t.Fatal("cannot create test EPF")
			}
		}
		q.Toolkit, q.Channel = "dvc", "test-a"
		put([]byte("other EPF"))
		start(ErrToolkit)
		if err = os.Remove(epf); err != nil {
			t.Fatal(err)
		}
		original, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal(err)
		}
		put(original)
		defer os.Remove(epf)
		if rdpenv.Dev {
			start(ErrToolkit)
		} else {
			want = append(want, "/Execute", epf, "/C", "startup;mode=dvc;channel=test-a;auth=password;pwd=sample")
			start(nil)
			want = want[:len(want)-4]
		}
		q.Toolkit, q.Channel = "", ""
	}
	saved := registry
	registry = strings.Replace(registry, "first", "changed", 1)
	if catalog().Databases[0].ID == q.ID {
		t.Fatal("old selection reusable after address change")
	}
	start(ErrTarget)
	registry = ""
	start(ErrTarget)
	registry = saved
	trusted = false
	start(ErrPlatform)
	trusted = true
	add(root, v, "changed")
	if catalog().Databases[0].ID == q.ID {
		t.Fatal("old selection reusable after platform change")
	}
	start(ErrPlatform)
	add(root, v, "new")
	add(other, v, "new")
	start(ErrPlatform)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	start(ErrPlatform)
	q.Image = ""
	start(ErrDenied)
	cfg = Config{TestOnly: true, Targets: []string{c.Databases[1].Target}}
	start(ErrDenied)
	legacy, err := discover(cfg, db, list)
	if err != nil || len(legacy.Databases) != 1 || legacy.Databases[0].ID == testID || legacy.Databases[0].Location != "" || len(legacy.Platforms) != 0 {
		t.Fatal("legacy grants broadened")
	}
}
