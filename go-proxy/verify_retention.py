"""TASK-029. Real MCP and a disposable file database. Never open an installed journal."""

import asyncio
import json
import shutil
import socket
import sqlite3
import tempfile
import time
import uuid
from contextlib import ExitStack, closing
from pathlib import Path
from urllib.request import ProxyHandler, build_opener

from local_file_stand import (
    ALPHA,
    ROOT,
    busy,
    checked_copy,
    client,
    start_proxy,
    stop,
    wait_until,
)
from package_local_rc import EPF, PINNED
from verify import call, query

EXE = ROOT / ".local/task029/toolkit-proxy.exe"
COUNTER = 'ХранилищеОбщихНастроек.Загрузить("QA029", "counter")'


async def run():
    if not __debug__:
        raise RuntimeError("Assertions required")
    with tempfile.TemporaryDirectory(prefix="qa029-") as folder, ExitStack() as stack:
        work = Path(folder)
        checked_copy(ROOT / "build" / EPF, work / "Toolkit.epf", PINNED[EPF])
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            port = s.getsockname()[1]
        cfg = work / "config.json"
        cfg.write_text(json.dumps({"port": port, "channels": [ALPHA]}))
        db = work / "journal/operations.sqlite3"
        channel = work / "exchange" / ALPHA
        url = f"http://127.0.0.1:{port}"
        endpoint = f"{url}/mcp?channel={ALPHA}"
        opener = build_opener(ProxyHandler({}))

        def launch(executable=EXE):
            proc = start_proxy(work, cfg, executable, False)
            stack.callback(stop, proc)
            return proc

        def scalar(sql):
            with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as con:
                return con.execute(sql).fetchone()[0]

        def update(proc, sql):
            assert proc.poll() is not None
            with closing(sqlite3.connect(db)) as con:
                con.executescript(sql)
                con.commit()

        async def health(proc, match, timeout=90):
            end = time.monotonic() + timeout
            while time.monotonic() < end:
                assert proc.poll() is None
                try:
                    with opener.open(url + "/health", timeout=2) as response:
                        h = json.load(response)
                except OSError:
                    await asyncio.sleep(0.1)
                    continue
                report = h.get("journal", {})
                if h["file_channel"] == "ready" and match(report):
                    return report
                await asyncio.sleep(0.25)
            raise TimeoutError("stand health")

        # Create a pre-TASK-029 schema, then migrate a closed copy.
        proc = launch(ROOT / "build/toolkit-proxy__26_D17_L34.exe")
        await health(proc, lambda _: True)
        stop(proc)
        old = work / "legacy.sqlite3"
        db.rename(old)
        shutil.copyfile(old, db)
        update(
            proc,
            """
        WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<10000)
        INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated,expires,result,result_bytes)
        SELECT n,'history',n,'old','execute_code','succeeded',1,1,0,json_object('data',printf('%08100d',n)),8111 FROM seq;
        """,
        )
        initial = db.stat().st_size
        proc = launch()
        initial_report = await health(proc, lambda r: r.get("keys") == 10000)
        assert initial_report["cleanup_interval_seconds"] == 86400
        await wait_until(
            lambda: (
                scalar("SELECT count(*) FROM operations WHERE state='result_expired'")
                >= 128
            ),
            proc,
        )
        stop(proc)
        partial = scalar("SELECT count(*) FROM operations WHERE state='result_expired'")
        assert 0 < partial < 10000
        print("Stopped during backlog", partial, "of 10000, bytes", initial)
        proc = launch()
        await health(proc, lambda r: r.get("keys") == 10000)
        app = client(stack, work, ALPHA, "client")
        lock = channel / "executor.lock"
        await wait_until(lock.is_file, app)
        await query(url + "/mcp", ALPHA)
        args = {
            "request_id": uuid.uuid4().hex,
            "code": f"""Счетчик = {COUNTER};
ХранилищеОбщихНастроек.Сохранить("QA029", "counter", ?(Счетчик = Неопределено, 1, Счетчик + 1));
Результат = 42;""",
            "wait_timeout_ms": 0,
        }

        async def submit(**changes):
            return await call(endpoint, "execute_code_operation", **(args | changes))

        first = await submit()
        ident = first["operation_id"]
        for _ in range(60):
            result = await call(endpoint, "get_operation", operation_id=ident)
            if result["status"] == "succeeded":
                break
            await asyncio.sleep(0.25)
        assert result["status"] == "succeeded" and result["result"]["data"] == 42, (
            result["status"]
        )
        clean = await health(
            proc, lambda r: r.get("expired") == 10000 and r.get("pending_delivery") == 0
        )
        print("After idle cleanup", clean)
        assert clean["free_pages"] > 0 and clean["stored_payload_bytes"] < 4096
        assert (
            scalar("SELECT count(*) FROM file_dispatch WHERE operation_id IS NOT NULL")
            == 1
        )
        await wait_until(lambda: not busy(lock), app)
        stop(proc)
        # Simulate TTL on the stopped stand. No get_operation until after collection.
        update(
            proc,
            """UPDATE operations SET expires=unixepoch()+2 WHERE channel='qa023-alpha';
        UPDATE operation_maintenance SET completed=unixepoch()-3600+6;""",
        )
        cfg.write_text(
            json.dumps(
                {"port": port, "channels": [ALPHA], "journal_cleanup_interval": "1h"}
            )
        )
        proc = launch()
        scheduled = await health(proc, lambda r: r.get("keys") == 10001)
        assert scheduled["cleanup_interval_seconds"] == 3600
        assert scalar("SELECT count(*) FROM operations WHERE state='succeeded'") == 1
        await asyncio.sleep(9)
        assert (
            scalar(
                "SELECT count(*) FROM operations WHERE state='result_expired' AND result IS NULL AND progress IS NULL"
            )
            == 10001
        )
        same = await submit()
        assert same["operation_id"] == ident and same["status"] == "result_expired"
        assert (await submit(code="Результат = 0;"))["error"] == "request_conflict"
        stop(proc)

        # Consume free pages with compact keys, saturate the key limit.
        update(
            proc,
            """
        WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<89999)
        INSERT INTO operations(id,channel,request_key,fingerprint,tool,state,created,updated)
        SELECT 'k'||n,'history','k'||n,'old','execute_code','result_expired',1,1 FROM seq;
        """,
        )
        proc = launch()
        full = await health(proc, lambda r: r.get("reason") == "key_limit")
        print("After reuse", full)
        assert (
            full["file_bytes"] <= clean["file_bytes"]
            and full["free_pages"] < clean["free_pages"]
        )
        same = await submit()
        assert (
            same["status"] == "result_expired"
            and same["operation_id"] == ident
            and same["result"] is None
        )
        assert (await submit(code="Результат = 0;"))["error"] == "request_conflict"
        denied = await submit(request_id=uuid.uuid4().hex)
        assert (
            denied["error"] == "operation_quota_exceeded"
            and denied["reason"] == "key_limit"
        )
        value = await call(endpoint, "execute_code", code=f"Результат = {COUNTER};")
        assert value["data"] == 1
        assert (
            scalar("SELECT count(*) FROM file_dispatch WHERE operation_id IS NOT NULL")
            == 1
        )
        assert scalar("SELECT count(*) FROM operations") == 100000
        assert scalar("PRAGMA quick_check") == "ok"
        print(
            "Preserved",
            ident,
            "result_expired, conflict, refused new key, counter=1, quick_check OK",
        )


if __name__ == "__main__":
    asyncio.run(run())
