package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Exercise the actual client transports with one URL and credential. Only the
// executors and credential store are stand-ins. No installed agent is modified.
func TestOwnerClientHandoff(t *testing.T) {
	for _, mode := range []string{"stream", "sse"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			var owners channelOwners
			var current atomic.Pointer[mcp.Server]
			get := func(*http.Request) *mcp.Server { return current.Load() }
			var handler http.Handler = mcp.NewStreamableHTTPHandler(get, &mcp.StreamableHTTPOptions{JSONResponse: true})
			if mode == "sse" {
				handler = mcp.NewSSEHandler(get, nil)
			}
			token := uuid.NewString()
			var revoked atomic.Bool
			var messages atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// The SDK replaces the query with ?sessionid=... on SSE POST.
				// The bearer selects a dedicated handler for this channel.
				message := mode == "sse" && r.Method == "POST" && r.URL.Query().Get("sessionid") != "" && !r.URL.Query().Has("channel")
				if (!message && r.URL.Query().Get("channel") != "Alpha") || revoked.Load() || r.Header.Get("Authorization") != "Bearer "+token {
					http.NotFound(w, r)
					return
				}
				if r.Method == "POST" {
					messages.Add(1)
				}
				handler.ServeHTTP(w, r)
			}))
			defer backend.Close()
			endpoint := backend.URL + "/mcp?channel=Alpha"
			hc := &http.Client{Transport: dvcAuth{token}}
			connect := func() *mcp.ClientSession {
				var tr mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc}
				if mode == "sse" {
					tr = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: hc}
				}
				client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
				s, err := client.Connect(ctx, tr, nil)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			var previous *mcp.ClientSession
			var lease *formLease
			var executed atomic.Int32
			call := func(s *mcp.ClientSession) (string, error) {
				res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "marker", Arguments: object{}})
				if err != nil {
					return "", err
				}
				return res.Content[0].(*mcp.TextContent).Text, nil
			}
			for i, via := range []routeTransport{routeHTTP, routeFile, routeDVC, routeHTTP, routeDVC, routeFile, routeHTTP} {
				if lease != nil {
					lease.leave()
					lease.owner.reconciled(lease.generation)
				}
				var reason string
				lease, reason = owners.reserve(channelBinding{name: "Alpha", database: "db"}, via, "form", uuid.NewString())
				if reason != "" || !lease.commit() {
					t.Fatal(reason)
				}
				stamp := lease.stamp()
				server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
				marker := fmt.Sprint(via, "/", stamp.generation)
				server.AddTool(&mcp.Tool{Name: "marker", InputSchema: object{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					text := "stale"
					if stamp.current() {
						executed.Add(1)
						text = marker
					}
					return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
				})
				current.Store(server)
				if previous != nil {
					if got, err := call(previous); err == nil && got != "stale" {
						t.Fatal("old handler", got)
					}
					previous.Close()
				}
				previous = connect()
				if got, err := call(previous); err != nil || got != marker || executed.Load() != int32(i+1) {
					t.Fatal(got, err, executed.Load())
				}
			}
			defer previous.Close()
			revoked.Store(true)
			if _, err := call(previous); err == nil || executed.Load() != 7 || messages.Load() == 0 {
				t.Fatal("revocation failed")
			}
		})
	}
}
