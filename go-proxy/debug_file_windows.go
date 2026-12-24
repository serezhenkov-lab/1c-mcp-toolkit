package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/windows"
)

// dbgsFileTransport keeps the debugger protocol in Go. Only HTTP exchanges
// with the terminal's configured dbgs cross the file channel.
type dbgsFileTransport struct {
	lane  *lane
	epoch uint64
	dir   string
}

func (t dbgsFileTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	data, err := io.ReadAll(io.LimitReader(req.Body, (64<<10)+1))
	if err != nil || len(data) > 64<<10 {
		return nil, errors.New("invalid dbgs request body")
	}
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prefix := filepath.Join(t.dir, uuid.NewString())
	request, response := prefix+".dbgs-request", prefix+".dbgs-response"
	defer os.Remove(request)
	defer os.Remove(response)
	if t.lane != nil {
		t.lane.owner.Lock()
		t.lane.mutex.Lock()
		stale := t.epoch != t.lane.epoch || t.lane.blocked || t.lane.restricted != ""
		t.lane.mutex.Unlock()
		if stale {
			t.lane.owner.Unlock()
			return nil, errors.New("consumer_changed")
		}
	}
	err = publish(request, object{"cmd": req.URL.Query().Get("cmd"),
		"dbgui": req.URL.Query().Get("dbgui"), "body": string(data)})
	if t.lane != nil {
		t.lane.owner.Unlock()
	}
	if err != nil {
		return nil, err
	}
	tick := time.NewTicker(75 * time.Millisecond)
	defer tick.Stop()
	for {
		reply, err := readObject(response, int64(6*dbgsResponseLimit(req.URL.Query().Get("cmd"))+4096))
		if err == nil {
			if message, _ := reply["error"].(string); message != "" {
				return nil, errors.New(message)
			}
			status, _ := reply["status"].(json.Number)
			code, _ := status.Int64()
			body, ok := reply["body"].(string)
			if !ok || code < 100 || code > 599 {
				return nil, errors.New("invalid dbgs file reply")
			}
			return &http.Response{StatusCode: int(code), Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}

type fileDebugger struct {
	localDebugger
	profiles *profileStore
	timer    *time.Timer
	recovery [32]byte
	lane     *lane
	alias    string
	endpoint fileDebugEndpoint
	dir      string
	number   int
}

func (d *fileDebugger) prepare(ctx context.Context) error {
	l := d.lane
	l.mutex.Lock()
	dir, epoch, blocked := l.directory, l.epoch, l.blocked || l.retired || l.restricted != ""
	l.mutex.Unlock()
	if dir == "" || blocked {
		return errors.New("file channel is unavailable")
	}
	id := uuid.NewString()
	binding := filepath.Join(dir, "debug-"+id)
	if err := os.Mkdir(binding, 0700); err != nil {
		return err
	}
	d.dir = binding
	if err := publish(filepath.Join(binding, "active"), object{"version": 1}); err != nil {
		return err
	}
	args := object{}
	if d.endpoint.port != 0 {
		args = object{"dbgs_host": d.endpoint.host, "dbgs_port": d.endpoint.port}
	}
	reply, err := l.send(ctx, &job{epoch: epoch, id: id, tool: "_debug_file_bind",
		args: args, done: make(chan object, 1)})
	if err != nil {
		return err
	}
	if reply["success"] != true {
		return fmt.Errorf("bind file debugger: %v", reply["error"])
	}
	result, _ := reply["result"].(object)
	number, _ := result["session_number"].(json.Number)
	value, _ := number.Int64()
	if value < 1 || value > 2147483647 {
		return errors.New("file channel returned an invalid 1C session number")
	}
	autoAlias, _ := result["infobase_alias"].(string)
	cluster, _ := result["clustered"].(bool)
	if d.endpoint.port != 0 && result["profile_bound"] != true {
		return errors.New("this Toolkit EPF does not support a dbgs address in the RDP channel profile")
	}
	if d.endpoint.port != 0 && autoAlias == "" {
		return errors.New("this 1C session did not report an infobase alias")
	}
	alias := d.alias
	if alias == "" {
		alias = autoAlias
	}
	d.number = int(value)
	d.client = dbgsClient{endpoint: "http://127.0.0.1/e1crdbg/rdbg", alias: alias,
		clusterServer: d.endpoint.port != 0 && cluster, http: &http.Client{
			Transport: dbgsFileTransport{dir: d.dir, lane: l, epoch: epoch}, Timeout: 8 * time.Second,
		}}
	return nil
}

func (d *fileDebugger) removeBinding() {
	if d.dir == "" {
		return
	}
	// Removing the marker stops its remote file worker.
	_ = removeFile(filepath.Join(d.dir, "active"))
	_ = os.Remove(d.dir)
	d.dir, d.number = "", 0
}

func (d *fileDebugger) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.finishProfile("shutdown")
	d.release()
	d.removeBinding()
}

func (d *fileDebugger) call(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if t := traceFrom(ctx); t != nil {
		t.event(callEvent{Tool: req.Params.Name})
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	name := req.Params.Name
	owner := req.Session.ID()
	if owner == "" {
		return fileDebugResult(nil, errors.New("file debugging requires a Streamable HTTP session"))
	}
	if d.session == nil && (name == "debug_attach" || name == "debug_status") {
		if err := d.prepare(ctx); err != nil {
			d.removeBinding()
			if name == "debug_status" {
				return fileDebugResult(object{"available": false, "reason": err.Error()}, nil)
			}
			return fileDebugResult(nil, err)
		}
		defer func() {
			if d.session == nil {
				d.removeBinding()
			}
		}()
	}
	existing := d.session
	previousOwner := d.owner
	var value any
	var err error
	if strings.HasPrefix(name, "debug_measure_") {
		value, err = d.profileCall(ctx, owner, name, req.Params.Arguments, req.Extra)
	} else if d.session != nil && d.session.measure != nil && name != "debug_status" && name != "debug_detach" {
		err = errors.New("stop and clear the measurement before using debugger commands")
	} else {
		var finalizeErr error
		if name == "debug_detach" && owner == d.owner {
			finalizeErr = d.finishProfile("detach")
		}
		value, err = d.callEmbedded(ctx, owner, d.number, name, req.Params.Arguments)
		err = errors.Join(finalizeErr, err)
	}
	if status, ok := value.(object); ok && name == "debug_status" && d.endpoint.port != 0 {
		status["infobase_alias"] = d.client.alias
		status["session_number"] = d.number
	}
	if (existing == nil || d.owner != previousOwner) && d.session != nil {
		session := d.session
		go func() {
			_ = req.Session.Wait()
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.session == session && d.owner == owner {
				if m := session.measure; m != nil && m.active && d.timer != nil {
					return
				}
				d.release()
				d.removeBinding()
			}
		}()
	}
	if existing != nil && d.session == nil {
		d.removeBinding()
	}
	return fileDebugResult(value, err)
}

func fileDebugResult(value any, callErr error) (*mcp.CallToolResult, error) {
	if callErr != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{
			&mcp.TextContent{Text: callErr.Error()},
		}}, nil
	}
	part, err := textPart(value)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{part}, StructuredContent: value}, nil
}

func (d *fileDebugger) mount(server *mcp.Server) {
	for _, tool := range append(measureTools(), profileTools()...) {
		server.AddTool(tool, d.call)
	}
	for _, item := range embeddedDebugCatalog(d.endpoint.port != 0)["tools"].([]object) {
		server.AddTool(&mcp.Tool{Name: item["name"].(string), Description: item["description"].(string),
			InputSchema: item["inputSchema"]}, d.call)
	}
}
