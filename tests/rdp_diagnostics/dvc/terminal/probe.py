"""MCP SDK client only. No terminal file I/O or protocol adapter."""
import asyncio
import json
import math
from pathlib import Path
import sqlite3
import statistics
import sys
import time
import uuid

from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client

root = Path(__file__).resolve().parents[4] / ".local/rdp066"
name = json.loads((root / "manifest.json").read_text())["channel"]
host = root / ("host-" + name)
port = json.loads((host / "config.json").read_text())["port"]
journal = host / "rdp/operations.sqlite3"


def check(ok, message):
    if not ok:
        raise RuntimeError(message)


def channel_token(db, channel):
    row = db.execute("""SELECT p.id,b.binding FROM dvc_profile p CROSS JOIN dvc_binding b
        WHERE p.singleton=1 AND b.name=? COLLATE BINARY AND b.bound=1""", (channel,)).fetchone()
    check(row and all(str(uuid.UUID(v)) == v for v in row), "Missing binding")
    return (host / "rdp" / f"mcp-{row[0]}-{row[1]}.token").read_text()


async def probe(session, db):
    summary = {"channel": name, "ms": []}
    batch = uuid.uuid4().hex

    async def call(tool, **args):
        reply = await session.call_tool(tool, args)
        check(not reply.isError and reply.structuredContent, str(reply.content)[:180])
        return reply.structuredContent["result"]

    async def ready():
        for _ in range(50):
            s = await call("get_channel_status")
            if s.get("transport") == "rdp_dvc" and s.get("can_dispatch"):
                return
            await asyncio.sleep(.1)
        raise RuntimeError("Not ready: " + s["reason"])

    await ready()
    if "--limits" in sys.argv:
        # A local rejection, a terminal-side size failure, then a small response.
        q = "ВЫБРАТЬ &Текст КАК Ответ"
        huge = await call("execute_query", query=q, params={"Текст": "я" * 524288},
                          request_id=batch + "-oversize")
        check(huge.get("error") == "message_too_large", str(huge)[:120])
        print("Request limit OK", flush=True)
        q = " ОБЪЕДИНИТЬ ВСЕ ".join([q] * 72)
        for n in (10000, 30000):
            value = "я" * n
            data = await call("execute_query", query=q, params={"Текст": value},
                              request_id=f"{batch}-{n}")
            if n == 10000:
                check(data.get("data") == [{"Ответ": value}] * 72, str(data)[:140])
                print("Verified 1440000 bytes of UTF-8 data", flush=True)
            else:
                check(data.get("error") == "message_too_large", str(data)[:140])
                print("Result limit OK", flush=True)
        out = await call("execute_query", query="ВЫБРАТЬ 43 КАК Ответ", request_id=batch + "-after")
        check(out.get("data") == [{"Ответ": 43}], "Recovery failed")
        await ready()
        print("Ready after both limits")
        return
    tools = {t.name for t in (await session.list_tools()).tools}
    check("execute_code" not in tools, "Unexpected tool")
    query = "ВЫБРАТЬ 42 КАК Ответ"
    for i in range(46):
        if i == 22:
            await asyncio.sleep(12)  # exercise ping/pong
        start = time.perf_counter()
        out = await call("execute_query", query=query, request_id=f"{batch}-{i}")
        ms = round(1000 * (time.perf_counter() - start), 2)
        check(out.get("success") and out.get("data") == [{"Ответ": 42}], str(out)[:240])
        if i:
            summary["ms"].append(ms)
        else:
            summary["warmup_ms"] = ms
        if i in (0, 21, 41, 45):
            print("Verified", i + 1, "responses", ms, "ms", flush=True)

    repeat = await call("execute_query", query=query, request_id=f"{batch}-0")
    check(repeat.get("data") == [{"Ответ": 42}], "Repeat failed")
    conflict = await call("execute_query", query="ВЫБРАТЬ 1", request_id=f"{batch}-0")
    check(conflict.get("error") == "request_conflict", "Conflict not detected")
    meta = await call("get_metadata", request_id=batch + "-meta")
    check(meta.get("success") and "data" in meta, str(meta)[:180])
    print("Metadata OK", flush=True)
    value = "яч" * 10000
    large = await call("execute_query", query="ВЫБРАТЬ &Текст КАК Ответ",
                       params={"Текст": value}, request_id=batch + "-large")
    check(large.get("data") == [{"Ответ": value}], "Large: " + str(large)[:150])
    bad = await call("execute_query", query="ВЫБРАТЬ ИЗ", request_id=batch + "-bad")
    check(bad.get("success") is False and bad.get("error"), "No query error")
    await ready()
    counts = db.execute("""SELECT count(*), count(digest), count(distinct operation)
        FROM operations JOIN dvc_delivery ON id=operation
        WHERE channel=? AND request_key LIKE ?""", (name, batch + "-%")).fetchone()
    check(counts == (49, 49, 49), str(counts))
    ms = sorted(summary["ms"])
    summary.update(batch=batch, p50=statistics.median(ms), p95=ms[math.ceil(.95*len(ms))-1],
                   maximum=ms[-1], operations=counts[0], digests=counts[1],
                   large_utf8_bytes=len(value.encode()), metadata=True, conflict=True, query_error=True)
    (host / ("result-" + batch + ".json")).write_text(json.dumps(summary))
    print({k: v for k, v in summary.items() if k not in ("ms", "batch")})


async def main():
    db = sqlite3.connect(journal.as_uri() + "?mode=ro", uri=True, isolation_level=None)
    if not db.execute("SELECT 1 FROM dvc_binding WHERE name=? AND bound=1", (name,)).fetchone():
        print("No BOUND yet")
        return
    token = channel_token(db, name)
    async with streamablehttp_client(f"http://127.0.0.1:{port}/mcp?channel={name}",
                                     headers={"Authorization": "Bearer " + token}) as (r, w, _):
        async with ClientSession(r, w) as session:
            await session.initialize()
            await probe(session, db)


if __name__ == "__main__":
    asyncio.run(main())
