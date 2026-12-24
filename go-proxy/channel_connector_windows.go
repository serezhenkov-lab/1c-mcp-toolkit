package main

import (
	"context"
	"net/http"
	"strings"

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
	stream := mcp.NewStreamableHTTPHandler(get, &mcp.StreamableHTTPOptions{JSONResponse: true})
	sse := mcp.NewSSEHandler(get, nil)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/mcp/message" || isSSERequest(req) {
			sse.ServeHTTP(w, req)
			return
		}
		stream.ServeHTTP(w, req)
	})
}
