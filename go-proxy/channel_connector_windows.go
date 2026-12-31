package main

import (
	"context"
	"errors"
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
	// History filters may select local sources. They are never routing IDs.
	historyFilter := req.Method == http.MethodGet && callHistoryPath(req.URL.Path) && debugHistorySource(name)
	if (!historyFilter && !validChannel.MatchString(name)) || len(req.URL.Query()["channel"]) > 1 {
		http.Error(w, "invalid channel", http.StatusBadRequest)
		return
	}
	if req.URL.Path == "/mcp/rdp" || req.URL.Path == "/ui" || strings.HasPrefix(req.URL.Path, "/ui/") {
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
	return channelAdapterHandler(func(*http.Request) *mcp.Server {
		h.router.Lock()
		l := h.lanes[r.name]
		h.router.Unlock()
		if l == nil || !h.owners.localActive(r.name) {
			return nil
		}
		server := toolServerWithDebugger(l, reg.j, h.index, overview, l.debugger)
		server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				return next(context.WithValue(ctx, protectedReader{}, r), method, req)
			}
		})
		return server
	}, r, true)
}

func channelMCPHandler(get func(*http.Request) *mcp.Server) http.Handler {
	return channelAdapterHandler(get, nil, false)
}

// Legacy SSE has no SDK Session.ID. Bind its debugger to the server-side GET,
// independent of both the continuation URL and client-supplied session headers.
type sseBindingKey struct{}
type sseBinding struct {
	channel, owner string
	lifetime       context.Context
	session        *mcp.ServerSession // assigned before ready permits the first POST
	profileKey     string
	invalidKey     bool
}

func channelAdapterHandler(get func(*http.Request) *mcp.Server, binding *dvcRoute, local bool) http.Handler {
	// The SDK looks up existing sessions by ID without calling get again.
	// Give each channel its own stream namespace, including DELETE requests.
	var streams sync.Map
	type sseSession struct {
		binding   *sseBinding
		transport *mcp.SSEServerTransport
		ready     chan struct{}
	}
	sessions := new(sync.Map)
	if binding != nil {
		sessions = &binding.sse
	}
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
			if !ok || len(req.URL.Query()["sessionid"]) != 1 {
				http.Error(w, "session not found on this channel; reconnect", http.StatusNotFound)
				return
			}
			s := entry.(sseSession)
			if s.binding.lifetime.Err() != nil || req.URL.Query().Has("channel") && s.binding.channel != name {
				http.Error(w, "session not found on this channel; reconnect", http.StatusNotFound)
				return
			}
			select {
			case <-s.ready:
				if s.binding.session == nil || s.binding.lifetime.Err() != nil {
					http.NotFound(w, req)
					return
				}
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
		if binding != nil && binding.h.registry != nil {
			// A protected POST must reach its original GET even after a
			// handoff: some SSE clients only listen for the RPC response on
			// that stream. Reject stale calls before any tool or lookup runs.
			owners := binding.h.owners
			stamp := owners.routeFor(binding.name)
			server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
				return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
					current := owners.routeFor(binding.name)
					if current != stamp || current.local != local {
						if call, ok := req.(*mcp.CallToolRequest); ok && call.Params != nil {
							return asMCP(call.Params.Name, failure("consumer_changed"))
						}
						return nil, errors.New("consumer_changed")
					}
					return next(ctx, method, req)
				}
			})
		}
		id := uuid.NewString()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		tr := &mcp.SSEServerTransport{Endpoint: req.URL.EscapedPath() + "?sessionid=" + id, Response: w}
		ready := make(chan struct{})
		stream := &sseBinding{channel: name, owner: "sse:" + uuid.NewString(), lifetime: req.Context()}
		// SSE has no RequestExtra. Preserve only the optional recovery credential
		// for the normal profile check, never an identity from the client.
		if keys := req.Header.Values(profileKeyHeader); len(keys) == 1 && len(keys[0]) >= 32 {
			stream.profileKey = keys[0]
		} else if len(keys) != 0 {
			// A malformed credential is never a request for keyless history.
			stream.invalidKey = true
		}
		sessions.Store(id, sseSession{stream, tr, ready})
		defer sessions.Delete(id)
		ss, err := server.Connect(context.WithValue(req.Context(), sseBindingKey{}, stream), tr, nil)
		stream.session = ss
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
