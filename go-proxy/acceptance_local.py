"""TASK-028. Disposable loopback ONLY. The counter is written by unmodified 1C."""

import asyncio
import json
import shutil
import socket
import sqlite3
import tempfile
import uuid
from contextlib import ExitStack, closing
from pathlib import Path

from check_rollback import check
from local_file_stand import (
    ALPHA,
    BETA,
    ROOT,
    busy,
    checked_copy,
    client,
    long_query,
    open_client,
    start_proxy,
    stop,
    wait_until,
)
from package_local_rc import EPF, PINNED, PROXY
from verify import call, query


async def acceptance(outcome):
    if not __debug__:
        raise RuntimeError("Assertions required")
    exe = PROXY
    with tempfile.TemporaryDirectory(prefix="qa028-") as folder, ExitStack() as stack:
        work = Path(folder)

        def install(candidate):
            if candidate:
                checked_copy(
                    ROOT / "build" / EPF,
                    work / "Toolkit.epf",
                    PINNED[EPF],
                )
            else:
                checked_copy(
                    ROOT / "build/MCPToolkit__26_12_7_0834.epf",
                    work / "Toolkit.epf",
                    "d1351e9bba27cbe2d30dfffb95ef954dd05d39ea0e9cf2c390769bdff26049af",
                )

        upgrade = outcome == "upgrade"
        install(not upgrade)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        cfg = work / "config.json"
        cfg.write_text(json.dumps({"port": port, "channels": [ALPHA, BETA]}))
        channel = work / "exchange" / ALPHA
        pointer = channel / "current.json"
        lock = channel / "executor.lock"
        db = work / "journal/operations.sqlite3"
        url = f"http://127.0.0.1:{port}/mcp"
        endpoint = url + "?channel=" + ALPHA

        def launch(binary, enabled):
            proc = start_proxy(work, cfg, binary, enabled)
            stack.callback(stop, proc)
            return proc

        def rows(sql):
            with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as con:
                return con.execute(sql).fetchall()

        async def online(proc):
            for _ in range(100):
                if proc.poll() is not None:
                    raise RuntimeError("Test proxy exited")
                try:
                    _, writer = await asyncio.open_connection("127.0.0.1", port)
                except OSError:
                    await asyncio.sleep(0.1)
                    continue
                writer.close()
                await writer.wait_closed()
                return await call(endpoint, "get_channel_status")
            raise TimeoutError("status")

        proc = launch(ROOT / "build/toolkit-proxy__26_12_7_0834.exe" if upgrade else exe, False)
        await wait_until(pointer.is_file, proc)
        app = client(stack, work, ALPHA, "client")
        await wait_until(lock.is_file, app)
        await query(url, ALPHA)
        await wait_until(lambda: not busy(lock), app)
        session = channel / json.loads(pointer.read_text())["session"]
        # Count actual writes in the disposable database, independently of SQLite.
        code = f'''Значение = ХранилищеОбщихНастроек.Загрузить("QA028", "counter");
ХранилищеОбщихНастроек.Сохранить("QA028", "counter", ?(Значение = Неопределено, 1, Значение + 1));
Запрос = Новый Запрос("{long_query()}");
Запрос.Выполнить();
Результат = 42;'''
        args = {"request_id": uuid.uuid4().hex, "code": code, "wait_timeout_ms": 0}
        accepted = await call(endpoint, "execute_code_operation", **args)
        ident = accepted["operation_id"]
        running = session / (ident + ".running")
        receipt = session / (ident + ".response.json")
        await wait_until(
            lambda: running.exists() and (session / (ident + ".fence.json")).exists(),
            app,
        )
        await asyncio.sleep(0.55)
        if upgrade:
            # Observe the legacy writer through MCP without competing for SQLite.
            for _ in range(80):
                prior = await call(endpoint, "get_operation", operation_id=ident)
                if prior["status"] not in ("running", "queued"):
                    break
                await asyncio.sleep(0.5)
            assert prior["status"] == "succeeded", (prior["status"], prior.get("error"))
            assert rows("select state from operations") == [("succeeded",)]
            await wait_until(lambda: not busy(lock) and not running.exists(), app)
            stop(app)
            stop(proc)
            install(True)
            shutil.copyfile(db, work / "before.sqlite3")
        else:
            assert running.exists() and not receipt.exists() and busy(lock)
            stop(proc)
            if outcome == "unknown":
                stop(app)
                assert running.exists() and not receipt.exists()
            else:
                await wait_until(receipt.is_file, app)
                assert json.loads(receipt.read_text("utf-8-sig"))["id"] == ident
        proc = launch(exe, outcome != "upgrade")
        status = await online(proc)
        if upgrade:
            app = open_client(stack, work, ALPHA, work / "client")
        if outcome == "unknown":
            assert status["admission"] == "blocked", status
            for _ in range(2):
                denied = await asyncio.wait_for(
                    call(endpoint, "execute_query", query="ВЫБРАТЬ 1"), 1
                )
                assert denied.get("error") == "file_channel_blocked", denied
        else:
            await wait_until(
                lambda: rows("select state from operations") == [("succeeded",)], proc
            )
            await query(url, ALPHA)
            assert app.poll() is None
        replay = await call(endpoint, "execute_code_operation", **args)
        assert replay.get("operation_id") == ident, replay
        assert replay["status"] == (
            "unknown" if outcome == "unknown" else "succeeded"
        ), replay
        assert rows("select id from operations") == [(ident,)]
        assert rows("select id from file_dispatch where operation_id is not null") == (
            [] if upgrade else [(ident,)]
        )
        if outcome == "unknown":
            app = open_client(stack, work, BETA, work / "client")
            lock = channel.parent / BETA / "executor.lock"
            await wait_until(lock.is_file, app)
            await query(url, BETA)
        observer = BETA if outcome == "unknown" else ALPHA
        value = await call(
            url + "?channel=" + observer,
            "execute_code",
            code='Результат = ХранилищеОбщихНастроек.Загрузить("QA028", "counter");',
        )
        assert value.get("data") == 1, value
        print(
            outcome,
            ident,
            replay["status"],
            replay.get("error"),
            "counter=1",
            flush=True,
        )
        await wait_until(lambda: not busy(lock), app)
        stop(app)

        try:
            check(work)
        except OSError:
            pass
        else:
            raise AssertionError("Live proxy lock ignored")
        stop(proc)
        try:
            check(work)
        except ValueError as exc:
            if outcome != "unknown" or str(exc) != "unresolved operation":
                raise
            print("Rollback denied", exc)
        else:
            assert outcome != "unknown"
            print("Clean rollback preflight passed")
            if upgrade:
                install(False)
                proc = launch(ROOT / "build/toolkit-proxy__26_12_7_0834.exe", False)
                app = open_client(stack, work, ALPHA, work / "client")
                await asyncio.wait_for(query(url, ALPHA), 30)
                prior = await call(endpoint, "execute_code_operation", **args)
                assert (
                    prior["operation_id"] == ident and prior["status"] == "succeeded"
                ), prior
                value = await call(
                    endpoint,
                    "execute_code",
                    code='Результат = ХранилищеОбщихНастроек.Загрузить("QA028", "counter");',
                )
                assert value.get("data") == 1, value
                print("Clean rollback with current journal, same ID and counter=1")


if __name__ == "__main__":
    asyncio.run(acceptance("upgrade"))
