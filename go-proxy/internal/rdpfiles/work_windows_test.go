package rdpfiles

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestWorkFreeSpace(t *testing.T) {
	c := folders(t)
	s := mustOpen(t, c)
	s.free = func() (uint64, error) { return 0, nil }
	if v, e := s.Space(); e != nil || !v.Complete || v.Receive == nil || *v.Receive != 0 {
		t.Fatal(v, e)
	}
	s.free = func() (uint64, error) { return 0, ErrSpace }
	if v, e := s.Space(); e != nil || v.Complete || v.Receive != nil || v.Send == nil {
		t.Fatal(v, e)
	}
	s.Close()
	if _, e := s.Space(); e == nil {
		t.Fatal("closed")
	}
}

func TestWorkTree(t *testing.T) {
	c := folders(t)
	s := mustOpen(t, c)
	dir := filepath.Join(c.Receive, "Второй уровень", "Группа")
	if e := os.MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	data := []byte("Данные")
	src := file(t, dir, "Проверка.xml", data)
	file(t, c.Receive, "А.csv", []byte("1"))
	rows, e := s.Find(t.Context(), Search{})
	if e != nil || len(rows.Files) != 2 || !rows.Complete || !rows.Valid() {
		t.Fatal(rows, e)
	}
	partial, e := s.Find(t.Context(), Search{Folder: "Второй уровень", Contains: "ПРОВЕР"})
	if e != nil || len(partial.Files) != 1 || partial.Files[0].SHA != checksum(data) {
		t.Fatal(partial, e)
	}
	files := []Selection{rows.Files[0].Selection, rows.Files[1].Selection}
	p := Preparation{ID: uuid.Must(uuid.NewV7()).String(), Files: files, Target: "Архив.zip"}
	v, e := s.Prepare(t.Context(), "archive_files", p)
	if e != nil || !v.Valid("archive_files") {
		t.Fatal(e, v)
	}
	zipped, e := os.ReadFile(filepath.Join(c.Send, p.Target))
	if e != nil || checksum(zipped) != v.SHA || int64(len(zipped)) != v.Size {
		t.Fatal("ZIP receipt")
	}
	z, e := zip.NewReader(bytes.NewReader(zipped), v.Size)
	if e != nil || len(z.File) != 2 {
		t.Fatal("ZIP size")
	}
	for i, f := range z.File {
		r, e := f.Open()
		if e != nil {
			t.Fatal(e)
		}
		b, e := io.ReadAll(r)
		r.Close()
		if e != nil || f.Name != files[i].Name || checksum(b) != files[i].SHA {
			t.Fatal("archive member")
		}
	}
	checkFile(t, src, data)
	p.Files = []Selection{partial.Files[0].Selection}
	p.Target = "Копия.xml"
	if _, e = s.Prepare(t.Context(), "copy_file", p); e != nil {
		t.Fatal(e)
	}
	dst := filepath.Join(c.Send, p.Target)
	checkFile(t, dst, data)
	if _, e = s.Prepare(t.Context(), "move_file", p); e != ErrExists {
		t.Fatal(e)
	}
	checkFile(t, src, data)
	p.Target = "Перенос.xml"
	dst = filepath.Join(c.Send, p.Target)
	if v, e = s.Prepare(t.Context(), "move_file", p); e != nil || !v.Moved || !v.Valid("move_file") {
		t.Fatal(v, e)
	}
	noFile(t, src)
	checkFile(t, dst, data)
}

func TestWorkGuards(t *testing.T) {
	for _, kind := range []string{"before", "after", "quota", "hardlink", "hash", "links", "partial"} {
		t.Run(kind, func(t *testing.T) {
			c := folders(t)
			if kind == "quota" {
				c.MaxTempBytes = 2
			}
			s := mustOpen(t, c)
			data := []byte("one")
			src := file(t, c.Receive, "Файл.xml", data)
			p := Preparation{ID: uuid.Must(uuid.NewV7()).String(), Target: "Готов.xml", Files: []Selection{{Name: "Файл.xml", SHA: checksum(data)}}}
			dst := filepath.Join(c.Send, p.Target)
			if kind == "partial" {
				file(t, c.Receive, "Код.ps1", []byte("private"))
				r, e := s.Find(t.Context(), Search{})
				if e != nil || r.Complete || len(r.Files) != 1 {
					t.Fatal(r, e)
				}
				return
			}
			if kind == "hash" {
				p.Files[0].SHA = checksum([]byte("diff"))
			}
			if kind == "hardlink" {
				if e := os.Link(src, filepath.Join(c.Logs, "other.xml")); e != nil {
					t.Fatal(e)
				}
			}
			if kind == "links" {
				for _, name := range []string{"..", "/test.xml", "../test.xml", "A//test.xml", "C:/test.xml", "a/../../x.xml", "x.xml:stream", "old.exe", "old.epf", "a/CON.xml", "TEST~1.xml", "a\\b.xml", "a./b.xml", strings.Repeat("x/", 7) + "a.xml"} {
					p.Files[0].Name = name
					if p.Valid("move_file") {
						t.Fatal("unsafe name", name)
					}
				}
				return
			}
			tmp := filepath.Join(c.Send, ".work-"+p.ID+".tmp")
			ctx := WithGuard(t.Context(), func() bool {
				if kind == "before" {
					_, e := os.Stat(tmp)
					return os.IsNotExist(e)
				}
				if kind == "after" {
					_, e := os.Stat(dst)
					return os.IsNotExist(e)
				}
				return true
			})
			v, e := s.Prepare(ctx, "move_file", p)
			checkFile(t, src, data)
			noFile(t, tmp)
			if kind == "after" {
				if e != nil || !v.Published || v.Moved || v.Reason != "copy_only" {
					t.Fatal(v, e)
				}
				checkFile(t, dst, data)
				return
			}
			if e == nil {
				t.Fatal("did not refuse", v)
			}
			noFile(t, dst)
		})
	}
}
