"""Build-time Go overlay for a disposable TASK-066 proxy. Never install it."""
import json
from pathlib import Path

repo = Path(__file__).resolve().parents[4]
out = repo / ".local/rdp066/limits"
out.mkdir(parents=True, exist_ok=True)
files = {}


def instrument(name, *edits):
    source = repo / "go-proxy" / name
    data = source.read_text(encoding="utf-8")
    for anchor, replacement in edits:
        if data.count(anchor) != 1:
            raise RuntimeError(f"Check {name}: {anchor}")
        data = data.replace(anchor, replacement)
    target = out / name
    target.write_text(data, encoding="utf-8")
    files[str(source)] = str(target)


instrument("dvc_mcp_windows.go", (
    "if err != nil || len(c.command) > s.w.lim.Request {",
    'fmt.Println("REQUEST_BYTES", len(c.command))\n'
    'if err != nil || len(c.command) > s.w.lim.Request {'))
instrument("dvc_windows.go",
           ('"regexp"', '"regexp"\n"runtime"'),
           ("type dvcHub struct {", "type dvcHub struct {\nlinks atomic.Int64"),
           ("w := &dvcWire{pipe: p,",
            'fmt.Println("LINK_OPEN", h.links.Add(1), h.memory.Load(), runtime.NumGoroutine())\n'
            'defer func(){fmt.Println("LINK_CLOSE",h.links.Add(-1),h.memory.Load(),runtime.NumGoroutine())}()\n'
            'w := &dvcWire{pipe: p,'),
           ('s.route.setState("idle", "")',
            's.route.setState("idle", "")\n'
            'fmt.Println("READY",s.route.h.links.Load(),s.route.h.memory.Load(),runtime.NumGoroutine())'),
           ("s.record(receiptEvent(out))",
            'fmt.Println("RESULT_BYTES",len(m.Body),len(packet.raw))\n'
            's.record(receiptEvent(out))'))
instrument("dvc_pipe_windows.go",
           ('"context"', '"context"\n"fmt"'),
           ('defer func() { <-slots }()', 'defer func() { <-slots; fmt.Println("PIPE_CLOSED", len(slots)) }()'))
(out / "overlay.json").write_text(json.dumps({"Replace": files}), encoding="utf-8")
