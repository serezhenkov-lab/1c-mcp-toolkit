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
			return s.inspect(ctx, "DefAlias", nil)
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

// A startup probe only registers and unregisters a UI. Once the form is
// live we can also read target IDs. No command here attaches to a target.
func (s *debugSession) inspect(ctx context.Context, alias string, targets *[]debugTarget) bool {
	if !validRef.MatchString(alias) {
		return false
	}
	endpoint := "http://127.0.0.1:" + strconv.Itoa(int(s.port)) + "/e1crdbg/rdbg?cmd="
	client := &http.Client{Transport: &http.Transport{DisableCompression: true, MaxResponseHeaderBytes: 8192}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	id := uuid.NewString()
	call := func(ctx context.Context, method, extra string) (string, bool) {
		body := `<?xml version="1.0" encoding="UTF-8"?><request xmlns="http://v8.1c.ru/8.3/debugger/debugRDBGRequestResponse"><infoBaseAlias>` + alias + `</infoBaseAlias><idOfDebuggerUI>` + id + "</idOfDebuggerUI>" + extra + "</request>"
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
		limit := 16 << 10
		if method == "getDbgAllTargetStates" {
			limit = 256 << 10
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
		if err != nil || len(data) > limit || resp.StatusCode != 200 || s.server.listener(s.port) != listenerOwned {
			return "", false
		}
		var result struct {
			XMLName xml.Name      `xml:"response"`
			Result  string        `xml:"result"`
			Targets []debugTarget `xml:"item>targetID"`
		}
		if len(data) != 0 && xml.Unmarshal(data, &result) != nil {
			return "", false
		}
		if method == "getDbgAllTargetStates" {
			*targets = result.Targets
		}
		return strings.TrimSpace(result.Result), true
	}
	v, ok := call(ctx, "attachDebugUI", "<options><foregroundAbility>true</foregroundAbility></options>")
	ok = ok && v == "registered"
	if ok && targets != nil {
		v, ok = call(ctx, "getDbgAllTargetStates", "")
		ok = ok && v == ""
	}
	// Even a cancelled or malformed reply may follow a successful registration.
	cleanup, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	v, detached := call(cleanup, "detachDebugUI", "")
	return ok && detached && (v == "1" || v == "unregistered" || v == "ok" || v == "")
}
