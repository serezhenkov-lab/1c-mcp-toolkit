package rdplaunch

import (
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "--dbgs-console" {
		if RunDebugConsole() != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestPrivateDebugServer(t *testing.T) {
	if os.Getenv("TOOLKIT_TEST_DBGS_LIVE") != "1" {
		t.Skip("opt in to a dedicated local debug service")
	}
	for _, v := range []string{"8.5.1.1529", "8.3.27.2342"} {
		t.Run(v, func(t *testing.T) {
			image := func(base string) Artifact {
				path := filepath.Join(os.Getenv("ProgramFiles"), "1cv8", v, "bin", base+".exe")
				data, e := os.ReadFile(path)
				if e != nil {
					t.Fatal(e)
				}
				return Artifact{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
			}
			l, e := net.Listen("tcp4", "127.0.0.1:0")
			if e != nil {
				t.Fatal(e)
			}
			defer l.Close()
			port := uint16(l.Addr().(*net.TCPAddr).Port)
			images := debugImages{image("1cv8"), DebugRegistration{Client: "1cv8", Version: v, Server: image("dbgs"), Port: port}}
			if s, e := openConsole(images); e == nil {
				s.close()
				t.Fatal("foreign listener accepted")
			}
			if loopbackListener(port, 0) != listenerOther {
				t.Fatal("listener disturbed")
			}
			l.Close()
			s, e := openConsole(images)
			if e != nil {
				t.Fatal("new console", e)
			}
			defer func() {
				state := s.close()
				if s.exitCode != nil {
					t.Log("dbgs cleanup", state, *s.exitCode)
				}
				if (state != "stopped" && state != "abnormal_exit") || loopbackListener(port, 0) != listenerAbsent {
					t.Error("server or listener not released")
				}
				if state != "stopped" && os.Getenv("TOOLKIT_REQUIRE_GRACEFUL_DBGS") == "1" {
					t.Error("graceful shutdown unconfirmed")
				}
			}()
			if !s.ready(t.Context()) {
				t.Fatalf("handshake %v", s.server.listener(port))
			}
			time.Sleep(1200 * time.Millisecond)
			if s.server.listener(port) != listenerOwned {
				t.Fatal("lost ownership")
			}
		})
	}
}
