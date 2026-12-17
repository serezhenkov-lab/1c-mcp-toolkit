"""TASK-028. Two independent private proxies. No installed config or journal."""

import asyncio
import json
import shutil
import socket
import tempfile
from contextlib import ExitStack
from pathlib import Path

from local_file_stand import (
    ALPHA,
    BETA,
    ROOT,
    caller,
    client,
    long_query,
    start_proxy,
    stop,
    wait_until,
)
from package_local_rc import PROXY
from verify import call, query
from verify_channel_status import seed
from verify_file_delivery import dispatch


async def run():
    if not __debug__:
        raise RuntimeError("Assertions required")
    exe = PROXY
    with (
        tempfile.TemporaryDirectory(prefix="qa028-rollout-") as folder,
        ExitStack() as stack,
    ):
        stands = []
        for enabled in (False, True):
            work = Path(folder) / ("enabled" if enabled else "observe")
            work.mkdir()
            with socket.socket() as sock:
                sock.bind(("127.0.0.1", 0))
                port = sock.getsockname()[1]
            cfg = work / "config.json"
            cfg.write_text(json.dumps({"port": port, "channels": [ALPHA, BETA]}))
            proc = start_proxy(work, cfg, exe, False)
            stack.callback(stop, proc)
            pointer = work / "exchange" / ALPHA / "current.json"
            for name in (ALPHA, BETA):
                await wait_until(
                    (work / "exchange" / name / "current.json").is_file, proc
                )
            await asyncio.sleep(0.5)
            stop(proc)
            ident, sid = seed(work)
            proc = start_proxy(work, cfg, exe, enabled)
            stack.callback(stop, proc)
            stands.append(
                (work, proc, pointer, ident, sid, f"http://127.0.0.1:{port}/mcp")
            )
        await asyncio.sleep(3)
        for enabled, (work, proc, pointer, ident, sid, url) in enumerate(stands):
            assert proc.poll() is None
            assert (json.loads(pointer.read_text())["session"] != sid) == bool(enabled)
            assert dispatch(work) == [
                (ident, "unknown" if enabled else "published", "")
            ]
            status = await call(url + "?channel=" + ALPHA, "get_channel_status")
            assert status["admission"] == "blocked", status
            print(work.name, ident, dispatch(work)[0][1], "blocked")

        # Two real forms with test-only per-entry markers, on the clean second lane.
        shutil.copyfile(ROOT / ".local/task026/Probe.epf", work / "Toolkit.epf")
        channel = work / "exchange" / BETA
        session = (
            channel / json.loads((channel / "current.json").read_text())["session"]
        )
        first = client(stack, work, BETA, "one")
        await wait_until((channel / "executor.lock").is_file, first)
        await query(url, BETA)
        second = client(stack, work, BETA, "two")
        await asyncio.sleep(10)
        endpoint = url + "?channel=" + BETA
        for i in range(2):
            reply = await call(endpoint, "execute_query", query=long_query())
            assert reply["data"] == [{"Итог": 90000000}], reply
            assert all(p.poll() is None for p in (first, second, proc))
        # Adopt a short client deadline after a real claim. The executor and
        # the proxy stay alive. No client retries this invocation.
        with caller(endpoint, long_query().replace("Итог", "ПослеТаймаута")) as waiting:
            await wait_until(lambda: len(list(session.glob("*.entered-*"))) == 4, proc)
            await asyncio.sleep(0.1)
            assert waiting.is_alive() and dispatch(work)[-1][1] == "published"
        await wait_until(lambda: dispatch(work)[-1][1] == "finished", proc)
        assert all(p.poll() is None for p in (first, second, proc))
        assert (
            json.loads((channel / "current.json").read_text())["session"]
            == session.name
        )
        stop(first)
        await query(url, BETA)
        records = dispatch(work)[1:]
        assert len(records) == 5
        for key, state, _ in records:
            assert (
                state == "finished" and len(list(session.glob(key + ".entered-*"))) == 1
            )
        print(
            "Two forms: five requests including timeout, five entries, second served after first exited"
        )


if __name__ == "__main__":
    asyncio.run(run())
