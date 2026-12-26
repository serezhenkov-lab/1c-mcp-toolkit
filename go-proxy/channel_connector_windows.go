package main

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Entry point shared by MCP and Toolkit. The ID is resolved before selecting
// an adapter. A rejected protected request must never reach a second handler.
type channelConnector struct {
	registry  *channelRegistry
	dormant   map[string]bool
	protected *dvcHub
	removal   *channelRemoval
	local     http.Handler
}

func channel(r *http.Request) string {
	name := r.URL.Query().Get("channel")
	if name == "" {
		return "default"
	}
	return name
}

func (c channelConnector) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	name := channel(req)
	if !validChannel.MatchString(name) || len(req.URL.Query()["channel"]) > 1 {
		http.Error(w, "invalid channel", http.StatusBadRequest)
		return
	}
	if req.URL.Path == "/ui" || strings.HasPrefix(req.URL.Path, "/ui/") {
		c.local.ServeHTTP(w, req)
		return
	}
	if c.registry.disabled(name) || c.dormant[strings.ToLower(name)] || c.removal != nil && c.removal.denied(name, req) {
		http.NotFound(w, req)
		return
	}
	if c.protected != nil && c.protected.route(name, w, req) {
		return
	}
	c.local.ServeHTTP(w, req)
}

// A separate SDK session store per protected binding keeps requests without
// a channel query (SSE POST) out of the anonymous store. The outer handler
// checks the credential on every request, including existing sessions.
func (r *dvcRoute) authenticatedLocalHandler() http.Handler {
	h := r.h
	reg := h.registry
	overview := &channelDirectory{router: h.router, lanes: h.lanes, scope: reg.cfg.DiscoveryChannels}
	return channelMCPHandler(func(*http.Request) *mcp.Server {
		h.router.Lock()
		l := h.lanes[r.name]
		h.router.Unlock()
		if l == nil || !h.owners.localActive(r.name) {
			return nil
		}
		server := toolServer(l, reg.j, h.index, overview)
		server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				return next(context.WithValue(ctx, protectedReader{}, r), method, req)
			}
		})
		return server
	})
}

func channelMCPHandler(get func(*http.Request) *mcp.Server) http.Handler {
	// The SDK looks up existing sessions by ID without calling get again.
	// Give each channel its own stream namespace, including DELETE requests.
	var streams sync.Map
	type sseSession struct {
		name      string
		transport *mcp.SSEServerTransport
		ready     chan struct{}
	}
	var sessions sync.Map
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		name := channel(req)
		if req.URL.Path != "/mcp/message" && !isSSERequest(req) {
			stream, ok := streams.Load(name)
			if !ok {
				if req.Header.Get("Mcp-Session-Id") != "" {
					http.Error(w, "session not found on this channel; reconnect", http.StatusNotFound)
					return
				}
				stream, _ = streams.LoadOrStore(name, mcp.NewStreamableHTTPHandler(get, &mcp.StreamableHTTPOptions{JSONResponse: true}))
			}
			stream.(http.Handler).ServeHTTP(w, req)
			return
		}
		// Legacy SSE clients replace the query with ?sessionid=... on POST.
		// Route only that implicit continuation to the original GET. An
		// explicit channel must agree before the SDK reads the MCP message.
		if req.Method == http.MethodPost {
			id := req.URL.Query().Get("sessionid")
			entry, ok := sessions.Load(id)
			if !ok || req.URL.Query().Has("channel") && entry.(sseSession).name != name {
				http.Error(w, "session not found on this channel; reconnect", http.StatusNotFound)
				return
			}
			s := entry.(sseSession)
			select {
			case <-s.ready:
				s.transport.ServeHTTP(w, req)
			case <-req.Context().Done():
			}
			return
		}
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", "GET, POST")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		server := get(req)
		if server == nil {
			http.Error(w, "no server available", http.StatusBadRequest)
			return
		}
		id := uuid.NewString()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		tr := &mcp.SSEServerTransport{Endpoint: req.URL.EscapedPath() + "?sessionid=" + id, Response: w}
		ready := make(chan struct{})
		sessions.Store(id, sseSession{name, tr, ready})
		defer sessions.Delete(id)
		ss, err := server.Connect(req.Context(), tr, nil)
		close(ready)
		if err != nil {
			return
		}
		stop := context.AfterFunc(req.Context(), func() { ss.Close() })
		defer stop()
		defer ss.Close()
		ss.Wait()
	})
}
