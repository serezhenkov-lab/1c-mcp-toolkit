package rdpproject

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"toolkit-proxy/internal/rdplaunch"
)

func testProjects(t *testing.T) (Registry, rdplaunch.Catalog) {
	t.Helper()
	dir := t.TempDir()
	const example = `{"default":"local","v8path":"C:\\Platform\\8.3.27.9\\bin","databases":[
 {"id":"local","name":"Сборка","type":"file","path":"C:\\db\\demo","user":"Builder","password":"only_local","toolkit":{"mode":"embedded","port":8044}},
 {"id":"remote","name":"Тест","type":"server","aliases":["тестовая","общая"],"branches":["feature/*"],"server":"lab","ref":"sample","v8path":"8.3.27.20","user":"Tester","password":"secret://env/AGENT_FIXTURE","toolkit":{"mode":"dvc","terminal":"lab","channel":"test-a"}},
 {"id":"other","type":"server","server":"lab","ref":"sample","branches":["feature/other"],"name":"Тест","user":"Other","aliases":["общая","remote"]}
 ]}`
	if os.WriteFile(filepath.Join(dir, ".v8-project.json"), []byte("\xef\xbb\xbf"+example), 0600) != nil || os.Mkdir(filepath.Join(dir, ".git"), 0700) != nil || os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/feature/other\r\n"), 0600) != nil {
		t.Fatal("fixture")
	}
	r, e := Read(dir)
	if e != nil || Branch(dir) != "feature/other" {
		t.Fatal(e)
	}
	c := rdplaunch.Catalog{Databases: []rdplaunch.Database{{ID: "build", Target: rdplaunch.Target("file", `C:\db\demo`, "", "")}, {ID: "rdp", Target: rdplaunch.Target("server", "", "lab", "sample")}}, Platforms: []rdplaunch.Platform{{Version: "8.3.27.9", Client: "1cv8"}, {Version: "8.3.27.20", Client: "1cv8"}}}
	if c.Databases[0].Target == "" || c.Databases[1].Target == "" {
		t.Fatal("missing target")
	}
	return r, c
}
func TestInstalledProjectAndRegistration(t *testing.T) {
	r, c := testProjects(t)
	t.Setenv("AGENT_FIXTURE", "demo-pass")
	for _, mode := range []string{"enterprise", "designer"} {
		p := &c.Platforms[1]
		p.Image = strings.Repeat("a", 64)
		s := Selection{Terminal: "lab", Database: "remote", SecretNames: []string{"AGENT_FIXTURE"}, Mode: mode}
		q, v, err := r.Resolve(s, c)
		if err != nil || q.ID != "rdp" || q.Image != p.Image || q.Mode != mode || q.Auth != "password" || q.User != "Tester" || q.Password != "demo-pass" || q.Toolkit != "" {
			t.Fatal("project selection", mode, err)
		}
		raw, err := json.Marshal(q)
		if err != nil || !strings.Contains(string(raw), "demo-pass") {
			t.Fatal("missing selected login")
		}
		for _, bad := range []string{"Builder", "only_local", "AGENT_FIXTURE", "Other", "branches", "aliases", "sample"} {
			if strings.Contains(string(raw), bad) {
				t.Fatal("unexpected data in launch request")
			}
		}
		p.Image = strings.Repeat("b", 64)
		if _, changed, err := r.Resolve(s, c); err != nil || changed == v {
			t.Fatal("platform change not reflected in selection")
		}
		q, _, err = (Registry{}).Resolve(Selection{Registration: "rdp", Mode: mode}, c)
		if err != nil || q.Image != p.Image || q.ID != "rdp" || q.Mode != mode || q.Auth != "interactive" || q.User != "" || q.Password != "" || q.Toolkit != "" {
			t.Fatal("one-time selection", mode, err)
		}
	}
}

func TestProjectSelection(t *testing.T) {
	r, c := testProjects(t)
	for _, x := range []struct{ id, branch, want string }{
		{"remote", "feature/other", "remote"}, {"ТЕСТОВАЯ", "", "remote"}, {"СБОРКА", "", "local"}, {"общая", "", ""}, {"Тест", "", ""}, {"wrong", "feature/other", ""}, {"", "feature/fix", "remote"}, {"", "feature/other", "other"}, {"", "main", "local"},
	} {
		d, e := r.Select(x.id, x.branch)
		if d.ID != x.want || (e == nil) != (x.want != "") {
			t.Fatal(x, e)
		}
	}
	q, version, e := r.Resolve(Selection{Local: true, Ensure: true}, c)
	if e != nil || q.Toolkit != "embedded" || q.Port != 8044 || q.Version != "8.3.27.9" || q.ID != "build" || q.User != "Builder" || q.Password != "only_local" || len(version) != 64 {
		t.Fatal("local", e)
	}
	t.Setenv("AGENT_FIXTURE", "a +%пароль")
	s := Selection{Database: "remote", Terminal: "lab", Ensure: true, SecretNames: []string{"AGENT_FIXTURE"}}
	q, v, e := r.Resolve(s, c)
	if e != nil || q.Toolkit != "dvc" || q.Channel != "test-a" || q.ID != "rdp" || q.User != "Tester" || q.Password != "a +%пароль" || q.Version != "8.3.27.20" || version == v {
		t.Fatal("remote", e)
	}
	b, _ := json.Marshal(q)
	for _, bad := range []string{"Builder", "only_local", "AGENT_FIXTURE", "Other", "branches", "aliases", "sample"} {
		if strings.Contains(string(b), bad) {
			t.Fatal("extra data")
		}
	}
	s.Database = "other"
	s.Channel = "test-a"
	s.Version = "8.3.27.20"
	q, w, e := r.Resolve(s, c)
	if e != nil || q.User != "Other" || q.Password != "" || q.Auth != "password" || w == v || q.Version != "8.3.27.20" {
		t.Fatal("account", e)
	}
	for _, test := range []struct {
		selection Selection
		want      error
	}{
		{Selection{Database: "remote", Terminal: "other"}, ErrMismatch},
		{Selection{Database: "local", Terminal: "lab"}, ErrMismatch},
		{Selection{Database: "remote", Terminal: "lab"}, ErrAuth},
		{Selection{Database: "remote", Terminal: "lab", Ensure: true, Channel: "foreign"}, ErrRoute},
		{Selection{Database: "other", Registration: "build"}, ErrMismatch},
		{Selection{Database: "other", Windows: true}, ErrAuth},
		{Selection{Database: "other", Version: "8.3.0.0"}, ErrPlatform},
		{Selection{Database: "other", Mode: "designer", Ensure: true}, ErrPlatform},
		{Selection{Database: "other", Client: "1cv8c"}, ErrPlatform},
	} {
		if q, v, e := r.Resolve(test.selection, c); e != test.want || q != (rdplaunch.Request{}) || v != "" {
			t.Fatal("fail closed", test.want, e)
		}
	}
	c.Databases = append(c.Databases, c.Databases[1])
	c.Databases[2].ID = "also"
	if _, _, e = r.Resolve(s, c); e != ErrChoose {
		t.Fatal("ambiguous registration", e)
	}
	s.Registration = "rdp"
	if _, _, e = r.Resolve(s, c); e != nil {
		t.Fatal(e)
	}
}
func TestOneOffAndLegacy(t *testing.T) {
	r, c := testProjects(t)
	for _, auth := range []string{"windows", "interactive"} {
		q, _, e := (Registry{}).Resolve(Selection{Registration: "rdp", Windows: auth == "windows", Mode: "designer"}, c)
		if e != nil || q.Auth != auth || q.User != "" || q.Password != "" || q.Version != "8.3.27.20" || q.Toolkit != "" {
			t.Fatal(e)
		}
	}
	r.Databases = r.Databases[2:]
	r.Default = "other"
	for _, mode := range []string{"enterprise", "designer"} {
		q, _, e := r.Resolve(Selection{Mode: mode}, c)
		if e != nil || q.Mode != mode || q.User != "Other" || q.Version != "8.3.27.9" {
			t.Fatal(e)
		}
	}
	r.SecureCommandLine = true
	if _, _, e := r.Resolve(Selection{}, c); e != ErrAuth {
		t.Fatal("insecure fallback", e)
	}
	r.SecureCommandLine = false
	r.Databases[0].Password = "secret://unknown"
	if _, _, e := r.Resolve(Selection{}, c); e != ErrAuth {
		t.Fatal("unresolved secret", e)
	}
	r.Databases[0].Environment = "production"
	if _, _, e := r.Resolve(Selection{}, c); e != ErrMismatch {
		t.Fatal(e)
	}
}
func TestProjectReadInvalid(t *testing.T) {
	r, c := testProjects(t)
	for _, bad := range []string{"dvc", "embedded", "bad", ""} {
		r.Databases[0].Toolkit.Mode = bad
		r.Databases[0].Toolkit.Channel = "mixed"
		if _, _, e := r.Resolve(Selection{Local: true, Ensure: true}, c); e != ErrRoute {
			t.Fatal("mixed settings", e)
		}
	}
	d := t.TempDir()
	for _, s := range []string{"{", "{}", `{"databases":[{"id":"a"},{"id":"a"}]}`, strings.Repeat("x", 1<<20+1)} {
		if os.WriteFile(filepath.Join(d, ".v8-project.json"), []byte(s), 0600) != nil {
			t.Fatal("fixture")
		}
		if _, e := Read(d); e == nil {
			t.Fatal("accepted invalid registry")
		}
	}
	if _, e := Read("."); e == nil {
		t.Fatal("relative project")
	}
}
