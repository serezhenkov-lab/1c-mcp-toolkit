package main

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
	"toolkit-proxy/internal/rdplink"
)

func TestPluginStreamSelection(t *testing.T) {
	for _, p := range []struct {
		prefix      string
		agent, form bool
		tag         byte
	}{
		{"MCPDhello", false, true, 1},
		{rdplink.Preface, true, false, 1},
		{rdplink.Preface, true, false, 2},
		{rdplink.Preface, false, false, 0},
		{"MCPA\x02\x01\x00\x00", false, false, 1},
		{"MCPA\x01\x02\x00\x00", false, false, 1},
		{"MCPB", false, false, 1},
	} {
		a, b := net.Pipe()
		go func() { defer b.Close(); b.Write([]byte(p.prefix)) }()
		called := false
		stream := splitDVC(t.Context(), a, pluginTag{p.tag}, func(ctx context.Context, c net.Conn, tag pluginTag) {
			called = true
			if tag[0] != p.tag {
				t.Fatal("tag")
			}
		})
		if p.agent != called || p.form != (stream != nil) {
			t.Fatalf("routing %+v", p)
		}
		if stream != nil {
			raw, e := io.ReadAll(stream)
			if e != nil || string(raw) != p.prefix {
				t.Fatal("lost form bytes")
			}
		}
		a.Close()
	}
}
func TestTaggedLegacyForm(t *testing.T) {
	h := testDVCHub(t)
	a, b := net.Pipe()
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), pluginKey{}, pluginTag{3}))
	defer cancel()
	stopped := make(chan struct{})
	go func() { defer close(stopped); defer a.Close(); h.serve(ctx, a) }()
	m := testHello()
	boundDVC(t, h, &dvcWire{pipe: b, lim: dvcMax}, m, nil)
	r := h.routes[m.Channel]
	r.mu.Lock()
	ok := r.active != nil && r.active.plugin == (pluginTag{3})
	r.mu.Unlock()
	b.Close()
	if !ok {
		t.Fatal("lost local connection identity")
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("leaked form")
	}
}
