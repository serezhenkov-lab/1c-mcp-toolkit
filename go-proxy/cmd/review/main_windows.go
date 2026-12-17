// Owner-only client for a local test proxy. No HTTP or MCP endpoint.
package main

import (
	"errors"
	"flag"
	"fmt"
	"golang.org/x/sys/windows"
	"io"
	"os"
	"time"
)

func run() error {
	pid := flag.Uint("pid", 0, "local test proxy PID")
	flag.Parse()
	if *pid == 0 || uint(uint32(*pid)) != *pid {
		return fmt.Errorf("expected -pid")
	}
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 2049))
	if err != nil || len(data) == 0 || len(data) > 2048 {
		return fmt.Errorf("expected one review JSON on stdin")
	}
	name, err := windows.UTF16PtrFromString(fmt.Sprintf(`\\.\pipe\toolkit-review-%d`, *pid))
	if err != nil {
		return err
	}
	var h windows.Handle
	for until := time.Now().Add(time.Second); ; {
		h, err = windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)

		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(until) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var server, n uint32
	if windows.GetNamedPipeServerProcessId(h, &server) != nil || server != uint32(*pid) {
		return fmt.Errorf("unexpected server")
	}
	if err = windows.WriteFile(h, data, &n, nil); err != nil {
		return err
	}
	var buf [128]byte
	if err = windows.ReadFile(h, buf[:], &n, nil); err != nil {
		return err
	}
	result := string(buf[:n])
	windows.WriteFile(h, []byte("received"), &n, nil)
	if result != "reviewed" {
		return fmt.Errorf("review rejected: %s", result)
	}
	fmt.Println(result)
	return nil
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
