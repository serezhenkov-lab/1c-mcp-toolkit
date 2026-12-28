package rdplaunch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

const testID = "5eeccf7d-9359-4939-9880-dde300d81066"

func TestOnlyHeldProcess(t *testing.T) {
	// Use a query-only handle to the test process and a fake window observer.
	// Do not launch an application or inspect the desktop.
	pid := windows.GetCurrentProcessId()
	h, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if e != nil {
		t.Fatal(e)
	}
	p := Process{handle: h, pid: pid, created: creationTime(h)}
	defer p.Close()
	if got := p.status(func(id uint32) (windowCheck, bool) { return windowCheck{visible: true, dialog: true}, id == pid }); got.State != "running" || got.PID != pid || !got.Window || !got.Dialog {
		t.Fatal(got)
	}
	if got := p.status(func(uint32) (windowCheck, bool) { return windowCheck{}, false }); got.State != "unknown" {
		t.Fatal(got)
	}
	p.pid++
	if got := p.status(nil); got.State != "unknown" {
		t.Fatal("mismatched PID")
	}
	p.pid = pid
	p.created.LowDateTime++
	if got := p.status(nil); got.State != "unknown" {
		t.Fatal("mismatched creation time")
	}
	if p.Close() != nil || p.Status().State != "unknown" {
		t.Fatal("reused closed handle")
	}
}

func TestDialogSignal(t *testing.T) {
	if !looksLikeDialog(true, "#32770", false) || !looksLikeDialog(true, "custom", true) ||
		looksLikeDialog(false, "#32770", true) || looksLikeDialog(true, "normal", false) {
		t.Fatal("dialog signal")
	}
}

func TestLoginPopup(t *testing.T) {
	for _, tc := range []struct {
		name, class, caption string
		style                uint32
		want                 bool
	}{
		{"enterprise", "V8Window0.350c50", "1С:Предприятие", 0x96040000, true},
		{"designer", "V8Window0.30e19", "1С:Предприятие", 0x96040000, true},
		{"english", "V8Window0.A02", "1C:Enterprise", 0x96040000, true},
		{"splash", "V8Window0.0", "1С:Предприятие", 0x94008400, false},
		{"main", "V8Window0.1b0db8", "1С:Предприятие", 0x16cf1000, false},
		{"designer-main", "V8Window0.40df2", "1С:Предприятие", 0x17cf1010, false},
		{"empty", "V8Window0.30e19", "", 0x96040000, false},
		{"suffix", "V8Window0.30e19", "1С:ПредприятиеX", 0x96040000, false},
		{"other", "OtherWindow", "1С:Предприятие", 0x96040000, false},
		{"bad-class", "V8Window0.badX", "1С:Предприятие", 0x96040000, false},
		{"child", "V8Window0.30e19", "1С:Предприятие", 0xd6040000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := loginPopupCandidate(tc.class, tc.style) && loginCaption(tc.caption); got != tc.want {
				t.Fatalf("dialog=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestRegistry(t *testing.T) {
	data := "\ufeff" + `[БП тест]
Connect=File="D:\Test File\";
ID=` + strings.ToUpper(testID) + `
Version=8.3
[БП тест]
ID=5429f245-3d57-4ee3-8fa9-b9756d9cd47f
Connect=Srvr="demo-lab:1541";Ref="Test2";
[Неверная]
Connect=File="D:\Test File";Pwd="never";
ID=42397f4f-4bb3-4f2c-8d28-e8ee88d8aa4d
[Недопустимый путь]
Connect=File="\\network\share";
ID=1c1907aa-f376-4097-a6f5-77a0b6b95633
`
	got, err := registrations([]byte(strings.ReplaceAll(data, "\n", "\r\n")))
	if err != nil || len(got) != 2 || got[0].ID != testID || got[0].Name != got[1].Name {
		t.Fatal("registration count or identity", err)
	}
	if got[0].Target != Target("file", "d:/Test File", "", "") || got[1].Target != Target("server", "", "DEMO-LAB:1541", "Test2") || got[0].Target == got[1].Target {
		t.Fatal("wrong address identity")
	}
	b, _ := json.Marshal(got)
	for _, s := range []string{"Test File", "demo-lab", "Test2", "never"} {
		if bytes.Contains(b, []byte(s)) {
			t.Fatal("connection data in catalog")
		}
	}
	if _, err = registrations([]byte(data + "[Дубль]\nID=" + testID + "\n")); err != ErrRegistry {
		t.Fatal("duplicate id", err)
	}
	for _, path := range []string{`D:\`, `D:relative`, `D:\root\..\other`, `D:\NUL`, `D:\root:ads`, `D:\trailing.`, `\\.\device`, `D:\bad" /Execute`} {
		if Target("file", path, "", "") != "" {
			t.Errorf("accepted %q", path)
		}
	}
	if Target("server", "", "lab:65536", "demo") != "" || Target("server", "", "lab", `test\other`) != "" {
		t.Fatal("invalid cluster")
	}
}

func TestArguments(t *testing.T) {
	db := registration{server: "lab", ref: "База"}
	r := Request{Mode: "enterprise", Client: "1cv8", Auth: "password", User: "Тестовый пользователь", Password: "a +;=ё%!", Toolkit: "embedded", Port: 6060}
	const epf = `C:\1C test\Toolkit.epf`
	check := func(want ...string) {
		t.Helper()
		args, e := arguments(r, db, epf)
		if e != nil {
			t.Fatal(e)
		}
		line := windows.ComposeCommandLine(append([]string{`C:\Test Platform\1cv8.exe`}, args...))
		argv, e := windows.DecomposeCommandLine(line)
		if e != nil || !slices.Equal(argv[1:], want) {
			t.Fatal("unexpected argument vector")
		}
	}
	check("ENTERPRISE", "/S", `lab\База`, "/N", r.User, "/P", r.Password, "/Execute", epf, "/C", "startup;mode=embedded;port=6060;auth=password;pwd=a+%2B%3B%3D%D1%91%25%21")
	if out := fmt.Sprintf("%v %+v %#v", r, r, &r); strings.Contains(out, r.Password) || strings.Contains(out, r.User) {
		t.Fatal("login in diagnostic")
	}
	r.Toolkit, r.Port, r.Channel, r.Password = "dvc", 0, "dev-1", ""
	check("ENTERPRISE", "/S", `lab\База`, "/N", r.User, "/Execute", epf, "/C", "startup;mode=dvc;channel=dev-1;auth=password;pwd=")
	r.Auth, r.User = "windows", ""
	check("ENTERPRISE", "/S", `lab\База`, "/WA", "/Execute", epf, "/C", "startup;mode=dvc;channel=dev-1;auth=windows")
	r.Mode, r.Toolkit, r.Channel = "designer", "", ""
	check("DESIGNER", "/S", `lab\База`, "/WA")
	r.Mode, r.Auth = "enterprise", "interactive"
	check("ENTERPRISE", "/S", `lab\База`)
	r.Auth, r.User = "password", "Tester"
	check("ENTERPRISE", "/S", `lab\База`, "/N", "Tester")
	r.Mode, r.Password = "designer", "test value"
	check("DESIGNER", "/S", `lab\База`, "/N", "Tester", "/P", "test value")
	for _, bad := range []Request{
		{Mode: "designer", Client: "1cv8c", Auth: "interactive"},
		{Mode: "designer", Client: "1cv8", Auth: "windows", Toolkit: "dvc", Channel: "ok"},
		{Mode: "enterprise", Auth: "windows", Password: "sample"},
		{Mode: "enterprise", Auth: "windows", Toolkit: "dvc", Channel: "ok;danger_confirm=true"},
		{Mode: "enterprise", Auth: "interactive", Toolkit: "embedded", Port: 65536},
		{Mode: "enterprise", Auth: "password", User: "Test", Password: "secret://env/SECRET"},
		{Mode: "enterprise", Auth: "password", User: "/Execute", Password: "sample"},
		{Mode: "enterprise", Auth: "password", User: "Test", Password: "x\n/P"},
		{Mode: "enterprise", Auth: "password", User: "Test", Password: `x" /Execute `},
	} {
		if _, e := arguments(bad, db, epf); e != ErrDenied {
			t.Fatal("unsafe request")
		}
	}
}

// Use actual image resources and file locks, but never start an installed
// client here. The registration and file database belong to this test.
func TestRegisteredPlatformSelection(t *testing.T) {
	if os.Getenv("TOOLKIT_TEST_PLATFORMS") != "1" {
		t.Skip("opt in to local 1C image checks")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "1Cv8.1CD"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	target := Target("file", root, "", "")
	cfg := Config{TestOnly: true, Targets: []string{target}}
	lookup := map[Platform]Artifact{}
	for _, version := range []string{"8.3.27.2342", "8.5.1.1529"} {
		for _, client := range []string{"1cv8", "1cv8c"} {
			path := filepath.Join(os.Getenv("ProgramFiles"), "1cv8", version, "bin", client+".exe")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			image := Artifact{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
			cfg.Platforms = append(cfg.Platforms, image)
			lookup[Platform{Version: version, Client: client}] = image
		}
	}
	calls := 0
	var selected string
	l := launcher{
		registrations: func() ([]registration, error) {
			return registrations([]byte(fmt.Sprintf("[Lab]\nID=%s\nConnect=File=\"%s\";\n", testID, root)))
		},
		version: platformVersion,
		spawn: func(path string, args []string) (*Process, error) {
			calls++
			selected = path
			if !slices.Equal(args[1:], []string{"/F", root, "/N", "Tester"}) {
				t.Fatal("unexpected arguments")
			}
			return &Process{}, nil
		},
	}
	for platform, image := range lookup {
		for _, mode := range []string{"enterprise", "designer"} {
			q := Request{ID: testID, Target: target, Client: platform.Client, Version: platform.Version, Mode: mode, Auth: "password", User: "Tester"}
			before := calls
			p, err := l.start(t.Context(), cfg, q)
			if mode == "designer" && platform.Client == "1cv8c" {
				if err != ErrDenied || calls != before {
					t.Fatal("designer with thin client")
				}
				continue
			}
			if err != nil || calls != before+1 || selected != image.Path {
				t.Fatal(platform, mode, "incorrect registration", err)
			}
			p.Close()
			t.Log(platform.Version, platform.Client, mode)
		}
	}
	before := calls
	q := Request{ID: testID, Target: target, Client: "1cv8", Version: "8.3.27.2342", Mode: "designer", Auth: "password", User: "Tester"}
	// A different installed release must never act as a fallback.
	cfg.Platforms[0].SHA256 = cfg.Platforms[2].SHA256
	if _, err := l.start(t.Context(), cfg, q); err != ErrPlatform || calls != before {
		t.Fatal("substituted version", err)
	}
}

func TestOwnerPinsAndLaunch(t *testing.T) {
	root := t.TempDir()
	add := func(name string) Artifact {
		t.Helper()
		path := filepath.Join(root, name)
		data := []byte("not executable " + name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return Artifact{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	}
	add("1Cv8.1CD")
	exe, epf := add("1cv8c.exe"), add("demo.epf")
	if platformVersion(exe.Path) != "" {
		t.Fatal("unversioned file accepted")
	}
	target := Target("file", root, "", "")
	db := registration{Database: Database{ID: testID, Target: target}, path: root}
	cfg := Config{TestOnly: true, Targets: []string{target}, Platforms: []Artifact{exe}, Toolkit: epf}
	r := Request{ID: testID, Target: target, Client: "1cv8c", Version: "8.3.27.2325", Auth: "windows", Mode: "enterprise", Toolkit: "dvc", Channel: "lab"}
	calls := 0
	l := launcher{
		registrations: func() ([]registration, error) { return []registration{db}, nil },
		version:       func(string) string { return "8.3.27.2325" },
		spawn: func(path string, args []string) (*Process, error) {
			calls++
			if path != exe.Path || !slices.Equal(args, []string{"ENTERPRISE", "/F", root, "/WA", "/Execute", epf.Path, "/C", "startup;mode=dvc;channel=lab;auth=windows"}) {
				t.Fatal("wrong test launch")
			}
			return &Process{}, nil
		},
	}
	p, err := l.start(t.Context(), cfg, r)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{exe.Path, epf.Path} {
		f, e := os.OpenFile(path, os.O_WRONLY, 0)
		if e == nil {
			f.Close()
			t.Fatal("trusted file not locked")
		}
	}
	if p.Status().State != "unknown" || p.Close() != nil || p.Close() != nil {
		t.Fatal("unobserved process")
	}
	if f, e := os.OpenFile(exe.Path, os.O_WRONLY, 0); e != nil {
		t.Fatal(e)
	} else {
		f.Close()
	}
	assertBlocked := func(want error) {
		t.Helper()
		if _, err := l.start(t.Context(), cfg, r); err != want || calls != 1 {
			t.Fatalf("expected %v, got %v, launches %d", want, err, calls)
		}
	}
	cfg.TestOnly = false
	assertBlocked(ErrDenied)
	cfg.TestOnly = true
	cfg.Guard = func() bool { return false }
	assertBlocked(ErrDenied)
	cfg.Guard = nil
	cfg.Targets = nil
	assertBlocked(ErrDenied)
	cfg.Targets = []string{target}
	db.Target = "changed"
	assertBlocked(ErrTarget)
	db.Target = target
	db.ID = "changed"
	assertBlocked(ErrTarget)
	db.ID = testID
	cfg.Platforms = []Artifact{exe, exe}
	assertBlocked(ErrPlatform)
	cfg.Platforms = []Artifact{exe}
	r.Version = "8.3.27.0"
	assertBlocked(ErrPlatform)
	r.Version = "8.3.27.2325"
	cfg.Toolkit = add("wrong.txt")
	assertBlocked(ErrToolkit)
	cfg.Toolkit = epf
	cfg.Toolkit.SHA256 = exe.SHA256
	assertBlocked(ErrToolkit)
	cfg.Toolkit = epf
	// A replacement at the same trusted path must fail before process creation.
	if err := os.WriteFile(epf.Path, []byte("other EPF"), 0600); err != nil {
		t.Fatal(err)
	}
	assertBlocked(ErrToolkit)
	cfg.Toolkit = add("demo.epf")
	cfg.Platforms = []Artifact{add("wrapper.exe")}
	assertBlocked(ErrPlatform)
	cfg.Platforms = []Artifact{exe}
	ctx, cancel := context.WithCancel(t.Context())
	l.registrations = func() ([]registration, error) { cancel(); return []registration{db}, nil }
	if _, err := l.start(ctx, cfg, r); err != context.Canceled || calls != 1 {
		t.Fatal("cancelled launch", err)
	}
	l.spawn = func(string, []string) (*Process, error) { return nil, errors.New("mock execution detail") }
	if _, err := l.start(t.Context(), cfg, r); err != ErrStart {
		t.Fatal("start leaked details")
	}
	if err := os.WriteFile(exe.Path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	assertBlocked(ErrPlatform)
}
