package rdplaunch

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Probe only the exact IPv4 loopback listener owned by the pinned process.
// Never attach to any target or route through system proxy settings.
func (s *debugSession) ready(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		switch s.server.listener(s.port) {
		case listenerOwned:
			return s.probe(ctx)
		case listenerAbsent:
		default:
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (s *debugSession) probe(ctx context.Context) bool {
	endpoint := "http://127.0.0.1:" + strconv.Itoa(int(s.port)) + "/e1crdbg/rdbg?cmd="
	client := &http.Client{Transport: &http.Transport{DisableCompression: true, MaxResponseHeaderBytes: 8192}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	id := uuid.NewString()
	call := func(method, extra string) (string, bool) {
		body := `<?xml version="1.0" encoding="UTF-8"?><request xmlns="http://v8.1c.ru/8.3/debugger/debugRDBGRequestResponse"><infoBaseAlias>DefAlias</infoBaseAlias><idOfDebuggerUI>` + id + "</idOfDebuggerUI>" + extra + "</request>"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+method, strings.NewReader(body))
		if err != nil || s.server.listener(s.port) != listenerOwned {
			return "", false
		}
		req.Header.Set("User-Agent", "1CV8")
		req.Header.Set("Accept", "application/xml")
		req.Header.Set("Content-Type", "application/xml; charset=utf-8")
		resp, err := client.Do(req)
		if err != nil {
			return "", false
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16385))
		if err != nil || len(data) > 16384 || resp.StatusCode != 200 || s.server.listener(s.port) != listenerOwned {
			return "", false
		}
		var result struct {
			Result string `xml:"result"`
		}
		if len(data) != 0 && xml.Unmarshal(data, &result) != nil {
			return "", false
		}
		return strings.TrimSpace(result.Result), true
	}
	v, ok := call("attachDebugUI", "<options><foregroundAbility>true</foregroundAbility></options>")
	if !ok || v != "registered" {
		return false
	}
	v, ok = call("detachDebugUI", "")
	return ok && (v == "1" || v == "unregistered" || v == "ok" || v == "")
}
