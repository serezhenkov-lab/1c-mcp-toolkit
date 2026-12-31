package main

import (
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Names is sorted and immutable after registration. A nil list means the
// route has not published a catalog, unlike a known, empty host catalog.
type toolPublication struct {
	Mode  string   `json:"mode"`
	Names []string `json:"names"`
}

func (p toolPublication) contains(name string) bool {
	_, found := slices.BinarySearch(p.Names, name)
	return found
}

// Use the actual SDK registrations, including optional groups. Do not infer
// the catalog from calls, a client's input, or the global tool definitions.
type toolRegistration struct {
	*mcp.Server
	publication toolPublication
}

func newToolRegistration(mode string) *toolRegistration {
	return &toolRegistration{
		Server:      mcp.NewServer(&mcp.Implementation{Name: "toolkit-proxy", Version: proxyVersion}, nil),
		publication: toolPublication{Mode: mode, Names: []string{}},
	}
}

func (s *toolRegistration) AddTool(tool *mcp.Tool, handler mcp.ToolHandler) {
	s.Server.AddTool(tool, handler)
	s.publication.Names = append(s.publication.Names, tool.Name)
}

func (s *toolRegistration) finish() toolPublication {
	slices.Sort(s.publication.Names)
	s.publication.Names = slices.Compact(s.publication.Names)
	return s.publication
}

// The host may change without recreating the SDK server. Only intersect
// its capabilities with registered names, never copy arbitrary client keys.
func (p toolPublication) forLaneLocked(l *lane) toolPublication {
	if p.Names == nil || l.host == nil && !l.hostReleased {
		return p
	}
	out := toolPublication{Mode: "host", Names: []string{}}
	if l.host != nil {
		for _, name := range p.Names {
			if l.host.tools[name] {
				out.Names = append(out.Names, name)
			}
		}
	}
	return out
}

func (l *lane) publicationLocked() toolPublication {
	p := l.publication.forLaneLocked(l)
	if l.catalogIndex != nil && p.Names != nil {
		now := time.Now()
		p.Names = slices.DeleteFunc(slices.Clone(p.Names), func(name string) bool {
			return !l.diagnosticAvailableLocked(l.catalogIndex[name], now)
		})
	}
	if d := l.httpDebug; d != nil {
		return p.filterHTTPDebug(d.validLocked(), d.freshLocked())
	}
	return p
}

func (r *dvcRoute) publicationLocked() toolPublication {
	return r.publication
}
