//go:build toolkit_dev

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Two separate 1C infobases and the real MCP client. Only the terminal
// connection is simulated. Never connect the test adapter to an installed proxy.
func TestRebindDev1C(t *testing.T) {
	if os.Getenv("TOOLKIT_ADMISSION_1C") != "1" || os.Getenv("TOOLKIT_REBIND_EPF_SHA256") == "" {
		t.Skip("requires verified Dev EPF and the disposable db83 stand")
	}
	alpha := startStandExecutor(t, "qa1", true)
	beta := startStandExecutor(t, "qa2", true)
	h := testDVCHub(t)
	m := testDVCMonitor(t, false, nil)
	m.management = true
	h.connectMonitor(m)
	hello := func(name string) dvcHello {
		x := testHello()
		x.Channel = name
		x.Tools = append(x.Tools, "execute_code")
		x.Caps = append(slices.Clone(x.Caps), rebindCap, "direct_code_v1")
		return x
	}
	attach := func(x dvcHello, worker *admissionExecutor) admissionPeer {
		w := rebindWire(t, h, rebindPeer)
		gen := boundDVC(t, h, w, x, nil)
		readyDVC(t, h, w, gen)
		return admissionPeer{worker, w, gen, h.routes[x.Channel], nil}
	}
	read := func(p admissionPeer, sdk *mcp.ClientSession, want int) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			res, err := sdk.CallTool(ctx, &mcp.CallToolParams{Name: "execute_code", Arguments: object{"code": p.scripts["read"], "execution_context": "server"}})
			if err == nil {
				b, _ := json.Marshal(res.StructuredContent)
				if res.IsError || !bytes.Contains(b, []byte(fmt.Sprintf(`"data":%d`, want))) {
					err = fmt.Errorf("unexpected 1C marker for %s", p.route.name)
				}
			}
			done <- err
		}()
		job, _ := p.start(t, "execute_code")
		p.finish(t, h, job, float64(want))
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		t.Logf("%s verified by MCP and independent marker %d", p.route.name, want)
	}
	old := hello("dev116-main")
	a := attach(old, alpha)
	former := clientDVC(t, h, old.Channel)
	read(a, former, 1161)
	sendDVC(t, a.wire, dClose, object{"generation": a.gen})
	receiveDVC(t, a.wire, dClosed)
	next := hello(old.Channel)
	next.DB = "v2:bsp:" + strings.Repeat("b", 64) + ":" + old.DB
	neighbor := hello("dev116-side")
	neighbor.DB = old.DB
	side := attach(neighbor, alpha)
	other := clientDVC(t, h, neighbor.Channel)
	read(side, other, 1161)
	b := attach(reserveCandidate(t, h, next), beta)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if res, err := former.CallTool(ctx, &mcp.CallToolParams{Name: "get_channel_status", Arguments: object{}}); err == nil && !res.IsError || ctx.Err() != nil {
		t.Fatal("old MCP session not conclusively rejected")
	}
	t.Log("old MCP session rejected")
	read(b, clientDVC(t, h, old.Channel), 1162)
	read(side, other, 1161)
	for worker, expected := range map[*admissionExecutor]int{alpha: 3, beta: 1} {
		calls := worker.counts(t, 0)
		if len(calls) != expected {
			t.Fatal("unexpected command count")
		}
		for _, n := range calls {
			if n != float64(1) {
				t.Fatal("replayed command")
			}
		}
	}
}
