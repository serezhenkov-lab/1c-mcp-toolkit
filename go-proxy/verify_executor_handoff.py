"""TASK-030: Windows, disposable 1C file databases and a private file proxy."""

import argparse
import asyncio
import json
import shutil
import socket
import sqlite3
import tempfile
import time
from contextlib import ExitStack, closing
from pathlib import Path

import win32file
from local_file_stand import (
    ALPHA,
    ROOT,
    busy,
    client,
    long_query,
    start_proxy,
    stop,
    wait_until,
)
from verify import call, query


async def verify(work, stack, epf, proxy, instrumented):
    shutil.copyfile(epf, work / "Toolkit.epf")
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    config = work / "config.json"
    config.write_text(json.dumps({"port": port, "channels": [ALPHA]}))
    server = start_proxy(work, config, proxy, False)
    stack.callback(stop, server)
    base = f"http://127.0.0.1:{port}/mcp"
    url = base + "?channel=" + ALPHA
    channel = work / "exchange" / ALPHA
    pointer = channel / "current.json"
    await wait_until(pointer.exists, server)
    folder = channel / json.loads(pointer.read_text())["session"]
    lock = channel / "executor.lock"
    first = client(stack, work, ALPHA, "owner")
    await wait_until(lock.exists, first)
    await query(base, ALPHA)
    await wait_until(lambda: not busy(lock), first)

    # The first client owns the request before the second starts polling.
    digits = " ОБЪЕДИНИТЬ ВСЕ ".join(f"ВЫБРАТЬ {i} КАК Н" for i in range(7))
    text = long_query() + f", ({digits}) КАК Т8"
    task = asyncio.create_task(call(url, "execute_query", query=text))
    fence = await wait_until(lambda: next(folder.glob("*.fence.json"), None), first)
    started = time.monotonic()
    second = client(stack, work, ALPHA, "waiting")
    result = await asyncio.wait_for(task, 90)
    elapsed = time.monotonic() - started
    assert result.get("data") == [{"Итог": 630000000}], result
    assert elapsed >= 10, "Insufficient overlap, increase query duration"
    await wait_until(lambda: not busy(lock) and not fence.exists(), first)
    stop(first)
    print("Owner exited after", round(elapsed, 2), "s", fence.name, flush=True)

    async def control():
        value = await asyncio.wait_for(
            call(url, "execute_query", query="ВЫБРАТЬ 1 КАК Ответ"), 10
        )
        assert value.get("data") == [{"Ответ": 1}], value
        assert second.poll() is None and server.poll() is None
        await wait_until(lambda: not busy(lock), second)

    start = time.monotonic()
    await control()
    print("Handoff", round(time.monotonic() - start, 3), "s", second.pid, flush=True)

    # Repeat with a known live poller and a deterministic interval > five polls.
    handle = win32file.CreateFile(str(lock), 0xC0000000, 1, None, 3, 0, None)
    try:
        await asyncio.sleep(7)
    finally:
        handle.Close()
    await control()
    status = await call(url, "get_channel_status")
    assert status["generation"] == 1 and status["admission"] == "open", status
    journal = work / "journal/operations.sqlite3"
    with closing(sqlite3.connect(journal.as_uri() + "?mode=ro", uri=True)) as db:
        rows = db.execute("SELECT id,state FROM file_dispatch").fetchall()
    assert len(rows) == 4 and all(state == "finished" for _, state in rows), rows
    assert [key for key, _ in rows].count(fence.name.split(".")[0]) == 1
    if instrumented:
        for key, _ in rows:
            assert len(list(folder.glob(key + ".entered-*"))) == 1, key
        print("PASS: one dispatcher entry per request")
    print("PASS: same standby, four finished dispatches", rows)

    # A directory instead of the lock file must still trip the error limit.
    saved = channel / "saved.lock"
    lock.rename(saved)
    try:
        lock.mkdir()
        await asyncio.sleep(7)
    finally:
        if lock.is_dir():
            lock.rmdir()
        saved.rename(lock)
    pending = asyncio.create_task(query(base, ALPHA))
    await asyncio.sleep(4)
    assert not pending.done() and second.poll() is None
    assert len(list(folder.glob("*.request.json"))) == 1
    client(stack, work, ALPHA, "fresh")
    await asyncio.wait_for(pending, 40)
    print("PASS: failed poller disconnected, fresh form handled pending request")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--epf", type=Path, required=True)
    parser.add_argument("--instrumented", action="store_true", help="Require Probe.epf entry markers")
    parser.add_argument("--proxy", type=Path, default=ROOT / "build/toolkit-proxy.exe")
    args = parser.parse_args()
    if not __debug__:
        parser.error("Assertions required")
    with tempfile.TemporaryDirectory(prefix="qa030-") as temp, ExitStack() as stack:
        asyncio.run(verify(Path(temp), stack, args.epf, args.proxy.resolve(strict=True), args.instrumented))
