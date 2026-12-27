package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Start the actual proxy with one additional permitted debugger. The only
// simulated part is a new form joining through the registration directory.
func TestDebugFileSchemaParity(t *testing.T) {
	const dynamic = "added"
	defs, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	endpoint := startCatalogProxyConfig(t, root, true, object{
		"auto_register": true, "debug_file_channels": []string{dynamic}, "monitor": object{"enabled": false},
	})
	read := func(channel string, sse bool) object {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		defer cancel()
		var transport mcp.Transport = &mcp.StreamableClientTransport{Endpoint: endpoint + channel}
		if sse {
			transport = &mcp.SSEClientTransport{Endpoint: endpoint + channel}
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "file-schemas", Version: "1"}, nil)
		session, err := client.Connect(ctx, transport, nil)
		if err != nil {
			t.Fatal(channel, err)
		}
		defer session.Close()
		list, err := session.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(channel, err)
		}
		if status := catalogCall(t, session, "get_channel_status", object{}); status["transport"] != "file" || status["channel"] != channel {
			t.Fatal("unexpected endpoint", status)
		}
		schemas := object{}
		for name, tool := range catalogRoute(t, list.Tools, defs, routeFile, true) {
			schemas[name] = tool.InputSchema
		}
		return schemas
	}
	type snapshot struct {
		profile, file string
		schemas       object
	}
	var snapshots []snapshot
	capture := func(profile, channel string) {
		t.Helper()
		for _, file := range []string{"streamablehttp_client.json", "sse_client.json"} {
			schemas := read(channel, file == "sse_client.json")
			if len(schemas) != 38 {
				t.Fatalf("%s %s: %d tools, want 38", profile, file, len(schemas))
			}
			if len(snapshots) != 0 {
				for name, original := range snapshots[0].schemas {
					if !reflect.DeepEqual(schemas[name], original) {
						t.Fatalf("%s %s: input schema differs for %s", profile, file, name)
					}
				}
			}
			t.Logf("%s %s: %d input schemas", profile, file, len(schemas))
			snapshots = append(snapshots, snapshot{profile, file, schemas})
		}
	}
	capture("file-debug", "file-a")
	folder := filepath.Join(root, "exchange", ".registration")
	probe, err := readObject(filepath.Join(folder, "probe.json"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	join := object{"version": 1, "channel": dynamic, "database_id": strings.Repeat("a", 64),
		"instance": uuid.NewString(), "attempt": id, "probe": probe["id"]}
	if err := publish(filepath.Join(folder, id+".join.json"), join); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(6 * time.Second); ; time.Sleep(30 * time.Millisecond) {
		reply, err := readObject(filepath.Join(folder, id+".reply.json"), 4096)
		if err == nil {
			if reply["success"] != true || reply["dynamic"] != true || reply["attempt"] != id {
				t.Fatal("dynamic registration failed", reply)
			}
			break
		}
		if time.Now().After(end) {
			t.Fatal(err)
		}
	}
	capture("file-debug-dynamic", dynamic)

	// Export only verified input schemas, never configuration, lease or IDs.
	if out := os.Getenv("TOOLKIT_FILE_DEBUG_SCHEMA_DIR"); out != "" {
		for _, s := range snapshots {
			dir := filepath.Join(out, s.profile)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(s.schemas)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, s.file), raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
