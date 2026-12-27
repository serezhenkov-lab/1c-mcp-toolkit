package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestFileDebuggerEpochCancelsPendingExchange(t *testing.T) {
	l := newLane("qa")
	l.fileChannel = true
	d := &fileDebugger{lane: l}
	l.debugger = d
	dir := t.TempDir()
	lifetime, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.binding = &fileDebugBinding{lifetime: lifetime, cancel: cancel}
	transport := dbgsFileTransport{lane: l, dir: dir, epoch: l.epoch, done: lifetime.Done()}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/?cmd=ping", strings.NewReader("test"))
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	result := make(chan error, 1)
	go func() {
		_, err := transport.RoundTrip(req)
		result <- err
	}()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		files, _ := filepath.Glob(filepath.Join(dir, "*.dbgs-request"))
		if len(files) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("debug request not published")
		}
	}
	l.mutex.Lock()
	l.endRegistrationLocked()
	l.mutex.Unlock()
	select {
	case err := <-result:
		if err == nil || err.Error() != "consumer_changed" {
			t.Fatal("wrong result after epoch change", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("still waiting for the old file worker")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("orphaned debug request", err)
	}
}

func TestFileDebuggerEpochChange(t *testing.T) {
	root, l, j := localFixture(t)
	_, fixture, _ := embeddedFixture(t)
	sent := relayFileDebug(t, l.directory, fixture.client)
	d := &fileDebugger{lane: l}
	l.debugger, d.profiles, d.onTimeout = d, fixture.profiles, d.removeBinding
	t.Cleanup(d.close)
	connect, _ := debugSSEServer(t, d)
	first, next := connect(l.name, "", ""), connect(l.name, "", "")
	attach := func(client *mcp.ClientSession) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		attached := make(chan bool, 1)
		go func() {
			out, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "debug_attach", Arguments: object{}})
			attached <- err == nil && !out.IsError
		}()
		var id string
		for id == "" {
			select {
			case <-ctx.Done():
				t.Fatal("missing debug binding")
			case <-attached:
				t.Fatal("attach skipped file binding")
			case <-time.After(5 * time.Millisecond):
				l.mutex.Lock()
				if l.active != nil && l.active.tool == "_debug_file_bind" {
					id = l.active.id
				}
				l.mutex.Unlock()
			}
		}
		waitRequest(t, l, id)
		markClaim(t, l, id)
		if err := publish(filepath.Join(l.directory, id+".response.json"), object{"id": id, "success": true, "result": object{"session_number": 7}}); err != nil {
			t.Fatal(err)
		}
		if err := l.reconcile(root, j); err != nil {
			t.Fatal(err)
		}
		if !<-attached {
			t.Fatal("attach failed")
		}
	}

	attach(first)
	start := debugSSECall(t, first, "debug_measure_start", object{"timeout_seconds": 30}, true)
	before := sent.Load()
	// Leave the MCP stream open and hold the debugger lock as an in-flight
	// call would. Revocation must not wait on this lock.
	d.mu.Lock()
	old, marker := d.binding, filepath.Join(d.dir, "active")
	l.mutex.Lock()
	l.endRegistrationLocked()
	l.mutex.Unlock()
	d.mu.Unlock()
	if old.lifetime.Err() == nil {
		t.Fatal("binding was not revoked")
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		d.mu.Lock()
		released := d.binding == nil && d.session == nil && d.timer == nil && d.dir == "" && d.owner == ""
		d.mu.Unlock()
		if released {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("previous owner retained the file debugger")
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) || sent.Load() != before {
		t.Fatal("cleanup retained the worker or sent dbgs commands to the new generation")
	}
	profile, err := d.profiles.load(l.name, start["measurement_id"].(string))
	if err != nil || profile.meta.Reason != "consumer_changed" || profile.meta.Collection != "unknown" {
		t.Fatal("interrupted profile not recorded as unconfirmed", err)
	}

	attach(next)
	d.cleanupBinding(old) // simulate a delayed cleanup after rebinding
	debugSSECall(t, first, "debug_detach", object{}, false)
	if debugSSECall(t, next, "debug_status", object{}, true)["attached"] != true {
		t.Fatal("late cleanup revoked the new owner")
	}
	// Also fence cached results if a call wins the race with cleanup.
	l.mutex.Lock()
	l.epoch++
	l.mutex.Unlock()
	before = sent.Load()
	debugSSECall(t, next, "debug_get_call_stack", object{}, false)
	d.mu.Lock()
	released := d.binding == nil && d.session == nil && d.owner == ""
	d.mu.Unlock()
	if !released || sent.Load() != before {
		t.Fatal("stale binding reused")
	}
}
