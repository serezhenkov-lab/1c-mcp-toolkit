"""Crash the disposable loopback child between execution and receipt. No live configuration."""

import argparse
import asyncio
import json
import os
import socket
import sqlite3
import subprocess
import tempfile
import time
import uuid
from contextlib import ExitStack, closing
from pathlib import Path

from channel_stand import FIXTURE, FIXTURE_HASH, ROOT, checked_copy, form, start_proxy, stop, verify_form
from local_file_stand import long_query
from verify import call


async def run(exe, epf, route, expiry=False):
    if not __debug__:
        raise RuntimeError("Assertions required")
    work = Path(tempfile.mkdtemp(dir=ROOT / ".local", prefix="channel-stand-"))
    print(work.name, route, flush=True)
    for key in ("qa1", "qa2"):
        (work / key).mkdir()
        checked_copy(FIXTURE, work / key / "1Cv8.1CD", FIXTURE_HASH)
    subprocess.run(["pwsh", "-NoProfile", "-File", Path(__file__).with_name("channel_preflight.ps1"),
                    "-Stand", work], check=True)
    os.environ["LOCALAPPDATA"] = str(work)
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    base = f"http://127.0.0.1:{port}"
    endpoint = base + "/mcp"
    url = endpoint + "?channel=alpha"
    addresses = {"http": base, "file": "file://" + str(work / "exchange")}
    cfg = work / "config.json"
    cfg.write_text(json.dumps(dict(port=port, channels=[], auto_register=True)))
    db = work / "journal/operations.sqlite3"
    key = uuid.uuid4().hex
    code = f'''Значение = ХранилищеОбщихНастроек.Загрузить("QA084", "{key}");
ХранилищеОбщихНастроек.Сохранить("QA084", "{key}", ?(Значение = Неопределено, 1, Значение + 1));
Запрос = Новый Запрос("{long_query()}");
Запрос.Выполнить();
Результат = 42;'''
    args = dict(request_id=key, code=code, wait_timeout_ms=0)

    def rows():
        with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True, timeout=1)) as conn:
            return conn.execute("SELECT id,state,event_seq,result_bytes,reserve_bytes FROM operations WHERE request_key=?",
                                (key,)).fetchall()

    async def verify_once(ident):
        replay = await call(url, "execute_code_operation", **args)
        assert replay["operation_id"] == ident and replay["status"] == "succeeded", replay
        assert replay["execution_outcome"] == "succeeded" and replay["result"]["data"] == 42, replay
        value = await call(url, "execute_code", code=f'Результат = ХранилищеОбщихНастроек.Загрузить("QA084", "{key}");')
        assert value.get("data") == 1, value
        record, = rows()
        assert record[0] == ident and record[1] == "succeeded" and record[3] > 0 and record[4] == 0, record
        print("PASS same operation, counter=1, data=42, reserve=0", flush=True)

    with ExitStack() as stack:
        def launch():
            proc = start_proxy(work, cfg, exe, False)
            stack.callback(stop, proc)
            return proc

        proc = launch()
        await asyncio.sleep(2)
        assert proc.poll() is None
        with form(work, epf, "qa1", "alpha", addresses[route]) as child:
            database = await verify_form(child, endpoint, "alpha", route)
            if expiry:
                # Test build only. Compress the dispatch deadline to 3 seconds.
                # A busy form must not pick up the second, expired operation.
                with form(work, epf, "qa2", "beta", base) as second:
                    assert await verify_form(second, endpoint, "beta", "http") != database
                    busy = await call(url, "execute_code_operation", request_id=uuid.uuid4().hex,
                                      code=code.replace("Запрос.Выполнить();",
                                                        "Для НомерЗамера = 1 По 3 Цикл Запрос.Выполнить(); КонецЦикла;"),
                                      wait_timeout_ms=0)
                    first = busy["operation_id"]
                    for _ in range(35):
                        state = await call(url, "get_operation", operation_id=first)
                        if state.get("status") == "running":
                            break
                        await asyncio.sleep(.1)
                    assert state["status"] == "running", state
                    marker = uuid.uuid4().hex
                    stale = dict(request_id=marker, wait_timeout_ms=0,
                                 code=f'ХранилищеОбщихНастроек.Сохранить("QA084", "{marker}", 1); Результат = 1;')
                    queued = await call(url, "execute_code_operation", **stale)
                    assert queued.get("status") == "queued", queued
                    check = await call(endpoint+"?channel=beta", "execute_query", query="ВЫБРАТЬ 85 КАК Итог")
                    assert check["data"][0]["Итог"] == 85, check
                    for _ in range(100):
                        value = await call(url, "get_operation", operation_id=first)
                        if value.get("status") not in ("running", "queued", "awaiting_approval"):
                            break
                        await asyncio.sleep(.3)
                    assert value.get("status") == "succeeded", value
                    expired = await call(url, "execute_code_operation", **stale)
                    assert expired["operation_id"] == queued["operation_id"], expired
                    assert expired["error"] == "start_deadline_exceeded", expired
                    assert expired["execution_outcome"] == "not_dispatched", expired
                    probe = await call(url, "execute_code", code=f'''Результат = Новый Массив;
Результат.Добавить(ХранилищеОбщихНастроек.Загрузить("QA084", "{key}"));
Результат.Добавить(?(ХранилищеОбщихНастроек.Загрузить("QA084", "{marker}") = Неопределено, 0, 1));''')
                    assert probe.get("data") == [1, 0], probe
                    print(route, "PASS counters=1/0, same expired ID, beta=85", flush=True)
                    return
            accepted = await call(url, "execute_code_operation", **args)
            ident = accepted["operation_id"]
            deadline = time.monotonic() + 25
            while time.monotonic() < deadline:
                # Ordinary code without approval may emit no lifecycle event.
                # Wait for the issue (and the actual file claim), then interrupt
                # during the slow query. The counter verifies execution separately.
                claimed = route == "http" or any((work / "exchange").rglob(ident + ".running"))
                if not claimed:
                    await asyncio.sleep(.03)
                    continue
                record, = rows()
                if record[:2] == (ident, "running") and claimed:
                    await asyncio.sleep(1.5)
                    stop(proc)
                    break
                if record[1] not in ("queued", "running"):
                    raise AssertionError(record[1:])
                await asyncio.sleep(.05)
            else:
                raise TimeoutError("No execution event")
            assert rows()[0][1] == "running" and rows()[0][3] == 0
            print("Interrupted before result commit", flush=True)
            await asyncio.sleep(5)
            proc = launch()
            deadline = time.monotonic() + 75
            while time.monotonic() < deadline:
                assert child.poll() is None and proc.poll() is None
                if rows()[0][1] == "succeeded":
                    break
                await asyncio.sleep(.25)
            else:
                raise TimeoutError(rows()[0][1:])
            assert await verify_form(child, endpoint, "alpha", route) == database
            await verify_once(ident)
        other = "http" if route == "file" else "file"
        with form(work, epf, "qa1", "alpha", addresses[other]) as child:
            assert await verify_form(child, endpoint, "alpha", other) == database
            await verify_once(ident)
            print(route, "to", other, "OK", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("proxy", type=Path)
    parser.add_argument("epf", type=Path)
    parser.add_argument("route", choices=["http", "file"])
    parser.add_argument("--expiry", action="store_true", help="requires an isolated build with startBudget=3s")
    args = parser.parse_args()
    asyncio.run(run(args.proxy.resolve(), args.epf.resolve(), args.route, args.expiry))
