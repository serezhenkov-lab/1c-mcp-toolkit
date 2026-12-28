package rdplaunch

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"golang.org/x/sys/windows"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestDebugListener(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := uint16(l.Addr().(*net.TCPAddr).Port)
	id := windows.GetCurrentProcessId()
	h, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, id)
	if e != nil {
		t.Fatal(e)
	}
	p := Process{handle: h, pid: id, created: creationTime(h)}
	defer p.Close()
	if v := p.listener(port); v != listenerOwned {
		t.Fatal(v)
	}
	if loopbackListener(port, 0) != listenerOther || loopbackListener(port, id+1) != listenerOther {
		t.Fatal("foreign")
	}
	p.created.HighDateTime++
	if p.listener(port) != listenerUnknown {
		t.Fatal("recycled")
	}
	p.created.HighDateTime--
	l.Close()
	if v := p.listener(port); v != listenerAbsent {
		t.Fatal(v)
	}
	p.Close()
	if p.listener(port) != listenerUnknown {
		t.Fatal("lost handle")
	}
}
func TestDebugListenerRejectsAmbiguity(t *testing.T) {
	const port = 17001
	b := make([]byte, 52)
	binary.LittleEndian.PutUint32(b, 1)
	b[4] = 2
	binary.BigEndian.PutUint16(b[12:], port)
	b[24] = 9
	if classifyListener(b, port, 9) != listenerOther {
		t.Fatal("wildcard")
	}
	b[8], b[11] = 127, 1
	if classifyListener(b, port, 9) != listenerOwned {
		t.Fatal("loopback")
	}
	copy(b[28:], b[4:28])
	b[0] = 2
	if classifyListener(b, port, 9) != listenerOther || classifyListener(b[:51], port, 9) != listenerUnknown {
		t.Fatal("duplicate or partial")
	}
}
func TestDebugPlatformInstalled(t *testing.T) {
	if os.Getenv("TOOLKIT_TEST_DBGS") != "1" {
		t.Skip("opt in to local version checks")
	}
	for _, version := range []string{"8.3.27.2342", "8.5.1.1529"} {
		dir := filepath.Join(os.Getenv("ProgramFiles"), "1cv8", version, "bin")
		image := func(name string) Artifact {
			path := filepath.Join(dir, name)
			b, e := os.ReadFile(path)
			if e != nil {
				t.Fatal(e)
			}
			return Artifact{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(b))}
		}
		client, server := image("1cv8.exe"), image("dbgs.exe")
		var files heldFiles
		defer files.close()
		if e := files.debugPair(client, server, version); e != nil {
			t.Fatal(e)
		}
		if files.debugPair(client, server, "8.3.0.0") == nil || files.debugPair(client, client, version) == nil {
			t.Fatal("wrong version or server")
		}
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		defer l.Close()
		cfg := Config{TestOnly: true, Platforms: []Artifact{client}, Debug: &DebugRegistration{Server: server, Client: "1cv8", Version: version, Port: uint16(l.Addr().(*net.TCPAddr).Port)}}
		if got := cfg.DebugPreflight(); got != "occupied" {
			t.Fatal(got)
		}
		l.Close()
		if got := cfg.DebugPreflight(); got != "absent" {
			t.Fatal(got)
		}
		cfg.Debug.Version = "8.3.0.0"
		if got := cfg.DebugPreflight(); got != "platform_mismatch" {
			t.Fatal(got)
		}
		cfg.Platforms = append(cfg.Platforms, client)
		if got := cfg.DebugPreflight(); got != "ambiguous" {
			t.Fatal(got)
		}
		cfg.TestOnly = false
		if cfg.DebugPreflight() != "not_configured" {
			t.Fatal("non-lab")
		}
		server.SHA256 = client.SHA256
		if files.debugPair(client, server, version) == nil {
			t.Fatal("changed server")
		}
		t.Log("pair", version)
	}
}
