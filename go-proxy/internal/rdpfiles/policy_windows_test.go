package rdpfiles

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestNamesRootsAndTrustedFiles(t *testing.T) {
	pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
	for _, name := range []string{"", "..", "..\\outside.epf", "sub/a.epf", "NUL.epf", "CON .epf", "COM1.xml",
		"C:\\windows\\a.epf", "\\\\host\\share\\a.epf", "\\\\?\\C:\\a.epf", "D:x.epf", "a.epf.", " .epf",
		"a.epf ", "a.epf:b.epf", "a.epf\x00.xml", "*.*", "a?b.xml", "x~1.xml", "x\u202e.xml", ".v8-project.json",
		".V8-project.JSON.xml", "profile.xml.bat", "task.ps1", "trusted.exe", "server.ini", "settings.json", "a.txt", "a.log"} {
		if allowed(name, false) {
			t.Errorf("accepted name %q", name)
		}
		r := request("upload")
		r.Target = name
		if _, err := pc.Run(t.Context(), owner, r, wire(t, server, owner), nil); err != ErrDenied {
			t.Errorf("%q: %v", name, err)
		}
		r = request("download")
		r.Source = name
		raw, _ := json.Marshal(message{Request: r, Step: "stat"})
		if _, err := server.Handle(t.Context(), owner, raw); err != ErrProtocol {
			t.Fatalf("remote accepted %q", name)
		}
	}
	trusted := file(t, pc.cfg.Send, "trusted.epf", []byte("trusted"))
	for _, c := range []Config{
		{Send: "..\\send"}, {Send: "\\root"}, {Send: "\\\\host\\share"}, {Send: "\\\\?\\C:\\share"}, {Send: "C:\\"},
		{Send: pc.cfg.Send, Receive: strings.ToUpper(pc.cfg.Send)},
		{Receive: pc.cfg.Send, Logs: filepath.Join(pc.cfg.Send, "logs")},
		{Send: pc.cfg.Send, Protected: []string{trusted}},
		{Receive: pc.cfg.Send, Protected: []string{strings.ToUpper(trusted)}},
		{Logs: pc.cfg.Send, Protected: []string{filepath.Dir(pc.cfg.Send)}},
		{Receive: pc.cfg.Receive}, // receiver already held by pc
		{MaxFileBytes: -1},
	} {
		s, err := Open(c)
		if err == nil {
			s.Close()
			t.Fatalf("unsafe configuration accepted: %+v", c)
		}
		if strings.Contains(err.Error(), "\\") {
			t.Fatal("system path in error")
		}
	}
	checkFile(t, trusted, []byte("trusted"))
	disabled := mustOpen(t, Config{})
	for _, r := range []Request{{Op: "read", Root: "logs", Source: "task.log"}, {Op: "list", Root: "send"}, request("download")} {
		if _, err := pc.Run(t.Context(), owner, r, wire(t, disabled, owner), nil); err != ErrDenied {
			t.Fatalf("disabled: %v", err)
		}
	}
}

func TestListingAndBoundedUTF8(t *testing.T) {
	pc, server := mustOpen(t, Config{}), mustOpen(t, folders(t))
	c := server.cfg
	for _, name := range []string{"первый.epf", "второй.xml", ".v8-project.json", "job.ps1", "config.ini", "token.log"} {
		file(t, c.Send, name, []byte("body"))
	}
	if err := os.Mkdir(filepath.Join(c.Send, "folder.epf"), 0700); err != nil {
		t.Fatal(err)
	}
	view := func(r Request) (Result, error) { return pc.Run(t.Context(), owner, r, wire(t, server, owner), nil) }
	r := Request{Op: "list", Root: "send", Limit: 1}
	page1, err := view(r)
	if err != nil || page1.Offset != 1 || !page1.More || page1.Size != 2 || len(page1.Files) != 1 || page1.Files[0].Name != "второй.xml" {
		t.Fatalf("page 1: %+v %v", page1, err)
	}
	r.Offset = page1.Offset
	page2, err := view(r)
	if err != nil || page2.Offset != 2 || page2.More || len(page2.Files) != 1 || page2.Files[0].Name != "первый.epf" {
		t.Fatalf("page 2: %+v %v", page2, err)
	}
	r = Request{Op: "list", Root: "receive"}
	page, err := view(r)
	if err != nil || page.Size != 0 || len(page.Files) != 0 {
		t.Fatalf("private files: %+v %v", page, err)
	}
	data := "Язык 1С\nГотово!"
	file(t, c.Logs, "отчёт.log", []byte(data))
	file(t, c.Logs, ".v8-project.json", []byte("private"))
	r = Request{Op: "read", Root: "logs", Source: "отчёт.log", Limit: 5}
	first, err := view(r)
	if err != nil || first.Offset != 4 || first.Text != "Яз" || !first.More || first.Size != int64(len(data)) {
		t.Fatalf("text: %+v %v", first, err)
	}
	r.Offset, r.Limit = first.Offset, 0
	rest, err := view(r)
	if err != nil || rest.More || rest.Offset != first.Size || first.Text+rest.Text != data {
		t.Fatalf("rest: %+v %v", rest, err)
	}
	r.Offset = 1
	if _, err := view(r); err != ErrProtocol {
		t.Fatalf("mid-rune: %v", err)
	}
	for _, bad := range []Request{{Op: "read", Root: "send", Source: "первый.epf"}, {Op: "read", Root: "logs", Source: ".v8-project.json"},
		{Op: "read", Root: "logs", Source: "отчёт.log", Limit: MaxRead + 1}, {Op: "list", Root: "logs", Limit: MaxList + 1},
		{Op: "list", Root: "../send"}, {Op: "read", Root: "logs", Source: "отчёт.log", Offset: -1}} {
		if _, err := view(bad); err != ErrDenied {
			t.Fatalf("bad view: %v", err)
		}
	}
	r = Request{Op: "read", Root: "logs", Source: "task.log", Offset: 8, Limit: 3}
	for _, line := range []string{"password=hidden", "/Pshort-hidden", "Авторизация пароль=hidden", "Authorization: Bearer hidden", strings.Repeat("ABcd", 30), "invalid\x00abc", "abc\xff"} {
		file(t, c.Logs, r.Source, []byte(line))
		if v, err := view(r); err != ErrDenied || v.Text != "" {
			t.Fatalf("unsafe fragment: %v", err)
		}
	}
}

func TestPinnedRootAndHardlinks(t *testing.T) {
	pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
	trusted := file(t, t.TempDir(), "trusted.xml", []byte("private"))
	r := request("upload")
	link := filepath.Join(pc.cfg.Send, r.Source)
	if err := os.Link(trusted, link); err != nil {
		t.Fatal(err)
	}
	if _, err := pc.Run(t.Context(), owner, r, wire(t, server, owner), nil); err != ErrDenied {
		t.Fatalf("read linked file: %v", err)
	}
	if err := os.Link(trusted, filepath.Join(server.cfg.Logs, "private.log")); err != nil {
		t.Fatal(err)
	}
	v, err := pc.Run(t.Context(), owner, Request{Op: "list", Root: "logs"}, wire(t, server, owner), nil)
	if err != nil || len(v.Files) != 0 {
		t.Fatal("linked file enumerated")
	}
	r.Source = "send.xml"
	file(t, pc.cfg.Send, r.Source, []byte("payload"))
	if err := os.Link(trusted, filepath.Join(server.cfg.Receive, r.Target)); err != nil {
		t.Fatal(err)
	}
	if _, err := pc.Run(t.Context(), owner, r, wire(t, server, owner), nil); err != ErrDenied {
		t.Fatal("write linked file")
	}
	checkFile(t, trusted, []byte("private"))
	if err := os.Rename(server.cfg.Receive, server.cfg.Receive+".renamed"); err == nil {
		t.Fatal("root moved while pinned")
	}
}

func TestSymlink(t *testing.T) {
	cfg := folders(t)
	other := t.TempDir()
	referent := file(t, other, "данные.xml", []byte("private"))
	if err := os.Symlink(referent, filepath.Join(cfg.Send, "link.xml")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	server := mustOpen(t, cfg)
	if _, err := server.send.read("link.xml"); err == nil {
		t.Fatal("followed symlink")
	}
	dirLink := filepath.Join(filepath.Dir(cfg.Logs), "through-link")
	if err := os.Symlink(other, dirLink); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(Config{Logs: dirLink}); err == nil {
		s.Close()
		t.Fatal("link accepted as root")
	}
	checkFile(t, referent, []byte("private"))
}

// Local test-only junction. Creating a directory mount point does not require
// the symbolic-link privilege. Both ends are disposable test directories.
func TestReparseAncestor(t *testing.T) {
	cfg := folders(t)
	link := filepath.Join(t.TempDir(), "junction")
	if err := os.Mkdir(link, 0700); err != nil {
		t.Fatal(err)
	}
	p, _ := windows.UTF16PtrFromString(link)
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatal(err)
	}
	target, _ := windows.UTF16FromString("\\??\\" + filepath.Dir(cfg.Send))
	n := uint16(len(target) * 2)
	var data bytes.Buffer
	for _, v := range []any{uint32(windows.IO_REPARSE_TAG_MOUNT_POINT), n + 10, uint16(0), uint16(0), n - 2, n, uint16(0), target, uint16(0)} {
		if err := binary.Write(&data, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	var ret uint32
	err = windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &data.Bytes()[0], uint32(data.Len()), nil, 0, &ret, nil)
	windows.CloseHandle(h)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, filepath.Join(link, filepath.Base(cfg.Send))} {
		if s, err := Open(Config{Send: path}); err == nil {
			s.Close()
			t.Fatal("junction accepted")
		}
	}
}

func TestProtocolRefusals(t *testing.T) {
	pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
	valid := message{Request: request("download"), Step: "stat"}
	b, _ := json.Marshal(valid)
	for _, bad := range [][]byte{nil, bytes.Repeat([]byte{' '}, wireLimit+1), append(bytes.Clone(b), '1'), append([]byte("{\"owner\":123,"), b[1:]...)} {
		if _, err := server.Handle(t.Context(), owner, bad); err != ErrProtocol {
			t.Fatalf("invalid frame: %v", err)
		}
	}
	if _, err := server.Handle(t.Context(), "", b); err != ErrProtocol {
		t.Fatal("empty owner")
	}
	for _, step := range []string{"put", "commit", "view", "run", ".."} {
		m := valid
		m.Step = step
		raw, _ := json.Marshal(m)
		if _, _, err := Inspect(raw); err != ErrProtocol {
			t.Fatalf("capability mix: %v", err)
		}
	}
	list := Request{Op: "list", Root: "send"}
	for _, bad := range []reply{{View: Result{Text: "file body"}}, {View: Result{Files: []Entry{{Name: "../data.xml", Size: 2}}}}, {Error: "C:\\secret"}, {View: Result{Size: -1}}} {
		res, err := pc.Run(t.Context(), owner, list, func(context.Context, json.RawMessage) (json.RawMessage, error) { return json.Marshal(bad) }, nil)
		if err == nil || strings.Contains(err.Error(), "secret") || res.Text != "" {
			t.Fatalf("unsafe remote response: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := pc.Run(ctx, owner, list, wire(t, server, owner), nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestPauseBeforePublication(t *testing.T) {
	pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
	r := request("upload")
	file(t, pc.cfg.Send, r.Source, []byte("example"))
	allowed := true
	call := wire(t, server, owner)
	_, err := pc.Run(t.Context(), owner, r, func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
		_, final, _ := Inspect(raw)
		if final {
			// Pause after hashing, while checking the final free space.
			server.free = func() (uint64, error) {
				allowed = false
				return 1 << 30, nil
			}
		}
		return call(WithGuard(ctx, func() bool { return allowed }), raw)
	}, nil)
	if err != ErrInterrupted || allowed {
		t.Fatal("late pause ignored", err)
	}
	noFile(t, filepath.Join(server.cfg.Receive, r.Target))
}

func TestGuardRevocationAndBrokenTransport(t *testing.T) {
	pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
	file(t, server.cfg.Logs, "probe.log", []byte("public"))
	read := Request{Op: "read", Root: "logs", Source: "probe.log"}
	checks := 0
	guarded := WithGuard(t.Context(), func() bool { checks++; return checks == 1 })
	view, err := pc.Run(guarded, owner, read, wire(t, server, owner), nil)
	if err != ErrInterrupted || checks != 2 || view.Text != "" {
		t.Fatalf("revoked while reading: %d %v", checks, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = pc.Run(ctx, owner, read, func(context.Context, json.RawMessage) (json.RawMessage, error) {
		cancel()
		return nil, ErrInterrupted
	}, nil)
	if err != ErrInterrupted {
		t.Fatalf("connection loss masked by cancellation: %v", err)
	}
}

func TestReplaceBetweenChunks(t *testing.T) {
	for _, op := range []string{"upload", "download"} {
		for _, swap := range []string{"source", "source_hardlink", "draft", "draft_hardlink", "final_hardlink"} {
			t.Run(op+"_"+swap, func(t *testing.T) {
				pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
				sender, receiver := pc, server
				if op == "download" {
					sender, receiver = server, pc
				}
				r := request(op)
				data := bytes.Repeat([]byte{7}, 2*ChunkSize+3)
				src := file(t, sender.cfg.Send, r.Source, data)
				trusted := file(t, t.TempDir(), "trusted.xml", []byte("trusted"))
				draft := filepath.Join(receiver.state.path, digest([2]string{owner, r.ID})+".part")
				target := filepath.Join(receiver.cfg.Receive, r.Target)
				_, err := pc.Run(t.Context(), owner, r, wire(t, server, owner), func(p Result) {
					if p.Offset != ChunkSize {
						return
					}
					if renameErr := os.Rename(receiver.cfg.Receive, receiver.cfg.Receive+".moved"); renameErr == nil {
						t.Fatal("pinned root replaced")
					}
					var path string
					switch swap {
					case "source", "source_hardlink":
						path = src
					case "draft", "draft_hardlink":
						path = draft
					case "final_hardlink":
						path = target
					}
					if path != target {
						if err := os.Rename(path, path+".old"); err != nil {
							t.Fatal(err)
						}
					}
					if strings.HasSuffix(swap, "hardlink") {
						if err := os.Link(trusted, path); err != nil {
							t.Fatal(err)
						}
					} else {
						if path == draft {
							file(t, receiver.state.path, filepath.Base(draft), data[:ChunkSize])
						} else {
							file(t, sender.cfg.Send, r.Source, data)
						}
					}
				})
				if err != ErrChanged && err != ErrIntegrity && err != ErrExists && err != ErrDenied {
					t.Fatalf("unsafe replacement: %v", err)
				}
				checkFile(t, trusted, []byte("trusted"))
				if strings.HasPrefix(swap, "source") {
					src += ".old"
				}
				checkFile(t, src, data)
				if swap == "final_hardlink" {
					checkFile(t, target, []byte("trusted"))
				} else {
					noFile(t, target)
				}
			})
		}
	}
}

func TestSafeStateAndJournalFailure(t *testing.T) {
	pc := mustOpen(t, folders(t))
	cfg := folders(t)
	cfg.State = t.TempDir()
	server := mustOpen(t, cfg)
	r := request("upload")
	file(t, pc.cfg.Send, r.Source, bytes.Repeat([]byte{22}, ChunkSize+3))
	stopAfterChunk(t, pc, server, r)
	key := digest([2]string{owner, r.ID})
	state := server.state.path
	server.Close()
	file(t, state, key+".job", []byte("{incomplete"))
	if srv, err := Open(cfg); err == nil {
		srv.Close()
		t.Fatal("corrupt journal accepted")
	}
	noFile(t, filepath.Join(cfg.Receive, r.Target))
	cfg = folders(t)
	if err := os.Mkdir(filepath.Join(cfg.Receive, ".rdpfiles-v1"), 0700); err != nil {
		t.Fatal(err)
	}
	if srv, err := Open(cfg); err == nil {
		srv.Close()
		t.Fatal("directory without explicit private ACL accepted")
	}
}

func TestControlDuringTransfer(t *testing.T) {
	pc, server := mustOpen(t, folders(t)), mustOpen(t, folders(t))
	r := request("upload")
	file(t, pc.cfg.Send, r.Source, bytes.Repeat([]byte{7}, 2*ChunkSize))
	file(t, server.cfg.Logs, "статус.log", []byte("готов"))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var controls int
	_, err := pc.Run(ctx, owner, r, wire(t, server, owner), func(res Result) {
		if res.Offset != ChunkSize {
			return
		}
		view, err := pc.Run(ctx, owner, Request{Op: "read", Root: "logs", Source: "статус.log"}, wire(t, server, owner), nil)
		if err != nil || view.Text != "готов" {
			t.Fatalf("control: %v", err)
		}
		controls++
	})
	if err != nil || controls != 1 {
		t.Fatalf("missed control: %v", err)
	}
}
