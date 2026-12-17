"""TASK-026. Private loopback processes and disposable copies of the file database."""

import argparse
import asyncio
import base64
import hashlib
import json
import shutil
import socket
import sqlite3
import tempfile
from contextlib import ExitStack, closing
from pathlib import Path

from local_file_stand import (
    ALPHA,
    ROOT,
    busy,
    caller,
    client,
    long_query,
    start_proxy,
    stop,
    wait_for_poll,
    wait_until,
)
from package_local_rc import EPF, PROXY
from verify import call, query


def dispatch(work):
    path = work / "journal/operations.sqlite3"
    with closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)) as db:
        return db.execute(
            "SELECT id,state,receipt FROM file_dispatch ORDER BY rowid"
        ).fetchall()


def check_entries(folder, ident, instrumented):
    if instrumented:
        assert len(list(folder.glob(ident + ".entered-*"))) == 1, ident


async def verify(proxy, epf, mode, instrumented):
    with tempfile.TemporaryDirectory(prefix="qa026-") as folder, ExitStack() as stack:
        work = Path(folder)
        shutil.copyfile(epf, work / "Toolkit.epf")
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        cfg = work / "config.json"
        cfg.write_text(json.dumps({"port": port, "channels": [ALPHA]}))
        process = start_proxy(work, cfg, proxy, False)
        stack.callback(stop, process)
        url = f"http://127.0.0.1:{port}/mcp"
        channel = work / "exchange" / ALPHA
        pointer = channel / "current.json"
        await wait_until(pointer.is_file, process)

        def ready():
            try:
                return channel / json.loads(pointer.read_text())["session"]
            except OSError:
                return None

        session = await wait_until(ready, process)
        app = client(stack, work, ALPHA, "test")
        lock = channel / "executor.lock"
        await wait_until(lock.is_file, app)
        await asyncio.wait_for(query(url, ALPHA), 25)
        await wait_until(lambda: not busy(lock), app, 12)
        negotiated = mode != "mixed"
        if "file_ack_version" in json.loads((session / "session.json").read_text()):
            assert dispatch(work)[0][2].startswith("v1:") == negotiated
        await asyncio.wait_for(query(url, ALPHA), 12)
        await wait_until(lambda: not busy(lock), app, 12)
        if not negotiated:
            assert not list(session.glob("*.ack.*"))
            print("Mixed pair OK", proxy.name, epf.name)
            return

        async def claimed():
            fence = await wait_until(
                lambda: next(session.glob("*.fence.json"), None), app, 12
            )
            ident = fence.name.split(".")[0]
            assert busy(lock) and (session / (ident + ".running")).exists()
            if instrumented:
                await wait_until(
                    lambda: list(session.glob(ident + ".entered-*")), app, 3
                )
            return ident

        endpoint = url + "?channel=" + ALPHA
        offline = channel / "offline"

        async def disconnect():
            # Windows may transiently deny a rename during a directory scan.
            # Retry only fault injection and fail if the response is already there.
            def hide():
                try:
                    session.rename(offline)
                except PermissionError:
                    return False
                return True

            await wait_until(hide, app, 1)

        if mode == "faults":
            assert instrumented
            # Drop the original stream in the test EPF after execution. The
            # response may still go only to the directory of the claim.
            task = asyncio.create_task(
                call(
                    endpoint,
                    "execute_query",
                    query=long_query().replace("Итог", "ЗакрытьПоток"),
                )
            )
            ident = await claimed()
            await disconnect()
            await wait_until(lambda: not busy(lock), app, 12)
            assert not task.done()
            offline.rename(session)
            result = await asyncio.wait_for(task, 15)
            assert result["data"] == [{"ЗакрытьПоток": 90000000}]
            check_entries(session, ident, True)
            await wait_until(lambda: not list(session.glob("*.ack.*")), app, 12)
            await asyncio.wait_for(query(url, ALPHA), 12)
            await wait_until(lambda: not busy(lock), app, 12)
            print("Stream lost, delivered once, polling resumed", ident)
            with caller(endpoint, long_query().replace("Итог", "Переполнение")):
                ident = await claimed()
                await wait_until((session / (ident + ".oversize")).is_file, app, 12)
                await asyncio.sleep(3)
                assert busy(lock)
                assert not (session / (ident + ".response.json")).exists()
                assert dispatch(work)[-1] == (ident, "published", "")
                check_entries(session, ident, True)
                print("32 MiB + 1 rejected, no replay", ident)
            return
        task = asyncio.create_task(call(endpoint, "execute_query", query=long_query()))
        ident = await claimed()
        await disconnect()
        await asyncio.sleep(5)
        assert not (offline / (ident + ".response.json")).exists()
        assert not task.done() and busy(lock)
        # Keep the proxy from writing the ack, even after committing the result.
        hidden = channel / "current.paused"
        pointer.rename(hidden)
        offline.rename(session)
        receipt = session / (ident + ".response.json")
        await wait_until(receipt.is_file, app, 10)
        data = receipt.read_bytes()
        stamp = receipt.stat().st_mtime_ns
        await asyncio.sleep(2.2)
        assert receipt.stat().st_mtime_ns == stamp and busy(lock)
        if instrumented:
            # Keep the original bytes intact. A conflicting receipt must never
            # be overwritten by the retry loop while Go is paused.
            saved = receipt.with_suffix(".saved")
            receipt.rename(saved)
            receipt.write_bytes(b"{}")
            await asyncio.sleep(2.2)
            assert busy(lock) and receipt.read_bytes() == b"{}"
            saved.replace(receipt)
        barrier = session / (ident + ".ack.json")
        barrier.mkdir()
        hidden.rename(pointer)
        result = await asyncio.wait_for(task, 18)
        assert (
            result["data"] == [{"Итог": 90000000}] and "file_ack_version" not in result
        )
        assert json.loads(data)["file_ack_version"] == 1
        await asyncio.sleep(2.2)
        assert busy(lock) and receipt.read_bytes() == data
        assert dispatch(work)[-1] == (
            ident,
            "finished",
            "v1:" + base64.b64encode(hashlib.sha256(data).digest()).decode(),
        )
        (session / barrier.name).rmdir()
        await wait_until(
            lambda: (
                not busy(lock)
                and not receipt.exists()
                and not list(session.glob("*.ack.*"))
            ),
            app,
            12,
        )
        check_entries(session, ident, instrumented)
        assert len(dispatch(work)) == 3
        print("Restored, one receipt, SHA-256 OK, lock released", ident)
        await asyncio.wait_for(query(url, ALPHA), 12)
        await wait_until(lambda: not busy(lock), app, 12)
        with caller(endpoint, long_query()):
            lost = await claimed()
            await disconnect()
            await asyncio.sleep(5)
            assert not (offline / (lost + ".response.json")).exists() and busy(lock)
            stop(app)
        offline.rename(session)
        replacement = client(stack, work, ALPHA, "replacement")
        await asyncio.to_thread(wait_for_poll, lock, replacement)
        await asyncio.sleep(3)
        assert len(dispatch(work)) == 5 and dispatch(work)[-1] == (
            lost,
            "published",
            "",
        )
        assert (session / (lost + ".running")).is_file()
        assert not (session / (lost + ".response.json")).exists()
        assert not list(session.glob("*.request.json"))
        check_entries(session, lost, instrumented)
        print("Lost buffer, no replay", lost)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=["mixed", "delivery", "faults"])
    parser.add_argument("--proxy", type=Path, default=PROXY)
    parser.add_argument("--epf", type=Path, default=ROOT / "build" / EPF)
    parser.add_argument("--instrumented", action="store_true")
    args = parser.parse_args()
    asyncio.run(
        verify(
            args.proxy.resolve(strict=True),
            args.epf.resolve(strict=True),
            args.mode,
            args.instrumented,
        )
    )
