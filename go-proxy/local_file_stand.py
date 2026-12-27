"""Local Windows file-proxy stand. No installed proxy, remote session or live database."""

import argparse
import asyncio
import hashlib
import json
import multiprocessing
import shutil
import socket
import sqlite3
import subprocess
import tempfile
import time
from contextlib import ExitStack, closing, contextmanager
from pathlib import Path

import pywintypes
import win32file
from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client
from package_local_rc import EPF, PINNED
from verify import call, query

ROOT = Path(__file__).resolve().parents[1]
FIXTURE = ROOT / ".local/core-check/db83/1Cv8.1CD"
CLIENT = Path(r"C:\Program Files\1cv8\8.3.27.2342\bin\1cv8c.exe")
CHANNELS = ("qa023-alpha", "qa023-beta")
ALPHA, BETA = CHANNELS


def stop(child):
    if child.poll() is None:
        child.terminate()
        child.wait(timeout=10)


def checked_copy(source, destination, digest):
    shutil.copyfile(source, destination)
    if hashlib.sha256(destination.read_bytes()).hexdigest() != digest:
        raise ValueError(f"Unexpected stand fixture: {source.name}")


def client(stack, work, channel, label):
    db = work / label
    db.mkdir()
    checked_copy(
        FIXTURE,
        db / "1Cv8.1CD",
        "45b004dfb50c7f4c9ffcaa6d8ffab48d6230ca5fe26decf8564fc64625adb01a",
    )
    return open_client(stack, work, channel, db)


def open_client(stack, work, channel, db):
    startup = subprocess.STARTUPINFO()
    startup.dwFlags |= subprocess.STARTF_USESHOWWINDOW
    startup.wShowWindow = subprocess.SW_HIDE
    child = subprocess.Popen(
        [
            CLIENT,
            "ENTERPRISE",
            "/F",
            db,
            "/N",
            "MVPTester",
            "/Execute",
            work / "Toolkit.epf",
            "/C",
            f"startup;mode=proxy;url=file://{work / 'exchange'};channel={channel}",
            "/DisableStartupDialogs",
            "/DisableStartupMessages",
            "/Out",
            db / "client.log",
        ],
        cwd=work,
        startupinfo=startup,
    )
    stack.callback(stop, child)
    return child


async def wait_until(check, process, timeout=40):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if process.poll() is not None:
            raise RuntimeError(
                f"Stand process {process.pid} exited: {process.returncode}"
            )
        value = check()
        if value:
            return value
        await asyncio.sleep(0.02)
    raise TimeoutError(f"Missing stand signal from {process.pid}")


def busy(path):
    try:
        handle = win32file.CreateFile(str(path), 0xC0000000, 1, None, 3, 0, None)
    except pywintypes.error as exc:
        if exc.winerror != 32:
            raise
        return True
    handle.Close()
    return False


def long_query():
    digits = " ОБЪЕДИНИТЬ ВСЕ ".join(f"ВЫБРАТЬ {i} КАК Н" for i in range(10))
    sources = ", ".join(f"({digits}) КАК Т{i}" for i in range(1, 8))
    return f"ВЫБРАТЬ СУММА(Т1.Н + Т7.Н) КАК Итог ИЗ {sources}"


def wait_for_poll(lock, replacement):
    # Observe a transient sharing violation on the existing lock. Never replace it.
    end = time.monotonic() + 40
    while time.monotonic() < end and replacement.poll() is None:
        if busy(lock):
            return
        time.sleep(0.001)
    raise TimeoutError("No replacement poll observed")


def run_caller(url, text, ready):
    async def send():
        async with (
            streamablehttp_client(url) as (reader, writer, _),
            ClientSession(reader, writer) as client_session,
        ):
            await client_session.initialize()
            ready.set()
            await client_session.call_tool("execute_query", {"query": text})

    asyncio.run(send())


@contextmanager
def caller(url, text):
    ready = multiprocessing.Event()
    process = multiprocessing.Process(target=run_caller, args=(url, text, ready))
    process.start()
    try:
        if not ready.wait(20):
            raise TimeoutError("MCP initialization failed")
        yield process
    finally:
        if process.is_alive():
            process.terminate()
        process.join(10)
        process.close()


async def baseline(stack, work, url, alpha, session, recover=False):
    lock = session.parent / "executor.lock"
    endpoint = url + "?channel=" + ALPHA
    result = await call(endpoint, "execute_query", query=long_query())
    assert result.get("data") == [{"Итог": 90000000}], result
    print("Long query OK", result.get("diagnostics"))
    await wait_until(
        lambda: (
            not list(session.glob("*.running"))
            and not list(session.glob("*.fence.json"))
        ),
        alpha,
    )
    # This separate command is deliberately interrupted after its own claim.
    # Simulate an MCP client process disappearing without waiting for SDK cleanup.
    with caller(endpoint, long_query().replace("Итог", "Сумма")):
        marker = await wait_until(
            lambda: next(session.glob("*.fence.json"), None), alpha
        )
        claimed = time.monotonic()
        ident = marker.name.split(".")[0]
        running = session / (ident + ".running")
        receipt = session / (ident + ".response.json")
        assert json.loads(marker.read_text("utf-8-sig")) == {
            "version": 1,
            "channel": ALPHA,
            "session": session.name,
            "id": ident,
        }
        await asyncio.sleep(0.2)
        assert running.exists() and busy(lock) and not receipt.exists()
        stop(alpha)
        assert not busy(lock) and running.exists() and not receipt.exists()
        print("Lost executor after claim", ident)

    # The old client is gone. Only the replacement can deny this open.
    replacement = client(stack, work, ALPHA, "replacement")
    await asyncio.to_thread(wait_for_poll, lock, replacement)
    print("Replacement observed holding executor.lock")
    if recover:
        pointer = session.parent / "current.json"
        await query(url, BETA)
        await wait_until(
            lambda: json.loads(pointer.read_text())["session"] != session.name,
            replacement,
            timeout=200,
        )
        await asyncio.sleep(0.5)
        assert running.exists() and not receipt.exists()
        reply = await asyncio.wait_for(
            call(endpoint, "execute_query", query="ВЫБРАТЬ 1 КАК Ответ"), 10
        )
        print(
            "Seconds from observed claim to control result", time.monotonic() - claimed
        )
        assert reply.get("data") == [{"Ответ": 1}], reply
        status = await call(endpoint, "get_channel_status")
        assert status["admission"] == "read_only", status
        assert status["recovery"]["command_id"] == ident, status
        assert status["recovery"]["retry_original"] is False, status
        for tool, args, reason in [
            (
                "execute_query",
                {"query": long_query().replace("Итог", "Сумма")},
                "file_repeat_blocked",
            ),
            (
                "execute_query",
                {"query": "ВЫБРАТЬ 1 ДЛЯ ИЗМЕНЕНИЯ"},
                "file_channel_read_only",
            ),
            (
                "execute_query",
                {"query": "ВЫБРАТЬ 1; ВЫБРАТЬ 2"},
                "file_channel_read_only",
            ),
            (
                "execute_query",
                {"query": "ВЫБРАТЬ &Н КАК Ответ", "params": {"Н": 2}},
                "file_channel_read_only",
            ),
            ("execute_code", {"code": "Результат = 1;"}, "file_channel_read_only"),
        ]:
            denied = await asyncio.wait_for(call(endpoint, tool, **args), 3)
            assert denied.get("error") == reason, denied
        await query(url, BETA)
        with closing(
            sqlite3.connect(
                (work / "journal/operations.sqlite3").as_uri() + "?mode=ro", uri=True
            )
        ) as db:
            assert db.execute(
                "SELECT state, reason FROM file_dispatch WHERE channel=? AND id=?",
                (ALPHA, ident),
            ).fetchall() == [("unknown", "delivery_unknown")]
            assert db.execute(
                "SELECT count(*) FROM file_dispatch WHERE channel=?", (ALPHA,)
            ).fetchone() == (4,)
        assert replacement.poll() is None
        print("RECOVERY: alpha returned 1, repeat and unsafe calls blocked, beta operational")
        return
    with caller(endpoint, "ВЫБРАТЬ 4 КАК Проверка") as probe:
        await query(url, BETA)
        end = time.monotonic() + 5
        while time.monotonic() < end:
            assert probe.is_alive() and not list(session.glob("*.request.json"))
            assert list(session.glob("*.running")) == [running]
            assert not receipt.exists() and replacement.poll() is None
            await asyncio.sleep(0.05)
        print("BASELINE: alpha stalled with replacement, beta operational")


def start_proxy(work, cfg, executable, recovery, *, debug_dbgs_port=None):
    return subprocess.Popen(
        [
            executable,
            *(["-local-file-recovery"] if recovery else []),
            *(["-debug-dbgs-port", str(debug_dbgs_port)] if debug_dbgs_port is not None else []),
            "-config",
            cfg,
            "-exchange",
            work / "exchange",
            "-journal-copy",
            work / "journal/operations.sqlite3",
        ],
        cwd=work,
        creationflags=subprocess.CREATE_NO_WINDOW,
    )


def check_dispatch(work, session):
    db = work / "journal/operations.sqlite3"
    con = sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)
    try:
        assert con.execute("SELECT count(*) FROM operations").fetchone() == (0,)
        rows = con.execute(
            "SELECT channel, state, cleaned, count(*) FROM file_dispatch "
            "WHERE role='active' AND tool='execute_query' AND operation_id IS NULL "
            "GROUP BY channel, state, cleaned ORDER BY channel, state"
        ).fetchall()
        assert rows == [
            (ALPHA, "finished", 1, 2),
            (ALPHA, "published", 0, 1),
            (BETA, "finished", 1, 2),
        ], rows
        active = next(session.glob("*.running"))
        fingerprint = hashlib.sha256(active.read_bytes()).hexdigest()
        row = con.execute(
            "SELECT session, id, fingerprint FROM file_dispatch WHERE state='published'"
        ).fetchall()
        assert row == [(session.name, active.stem, fingerprint)], row
        print("Dispatch journal OK", rows)
    finally:
        con.close()


async def check_operation(work, url):
    endpoint = url + "?channel=" + BETA
    args = {
        "request_id": "local-dispatch-test",
        "code": "Результат = 6 * 7;",
        "wait_timeout_ms": 0,
    }
    original = await call(endpoint, "execute_code_operation", **args)
    ident = original["operation_id"]
    duplicate = await call(endpoint, "execute_code_operation", **args)
    assert duplicate["operation_id"] == ident, duplicate
    conflict = await call(
        endpoint, "execute_code_operation", **{**args, "code": "Результат = 0;"}
    )
    assert conflict.get("error") == "request_conflict", conflict
    for _ in range(50):
        status = await call(endpoint, "get_operation", operation_id=ident)
        if status["status"] in ("awaiting_approval", "succeeded", "rejected"):
            break
        await asyncio.sleep(0.2)
    else:
        raise RuntimeError(f"Operation did not reach 1C: {status['status']}")
    db = work / "journal/operations.sqlite3"
    con = sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)
    try:
        assert con.execute("SELECT id FROM operations").fetchall() == [(ident,)]
        assert con.execute(
            "SELECT id, operation_id FROM file_dispatch WHERE tool='execute_code'"
        ).fetchall() == [(ident, ident)]
        print(
            "One dispatch for repeated key, conflict rejected, status:",
            status["status"],
        )
    finally:
        con.close()


async def run(mode, executable, candidate=False):
    with tempfile.TemporaryDirectory(prefix="qa023-") as folder, ExitStack() as stack:
        work = Path(folder)
        checked_copy(
            ROOT / "build" / EPF
            if candidate
            else ROOT / "build/MCPToolkit__26_12_7_0834.epf",
            work / "Toolkit.epf",
            PINNED[EPF]
            if candidate
            else "d1351e9bba27cbe2d30dfffb95ef954dd05d39ea0e9cf2c390769bdff26049af",
        )
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        cfg = work / "config.json"
        cfg.write_text(json.dumps({"port": port, "channels": CHANNELS}))
        proxy = start_proxy(work, cfg, executable, mode == "recovery")
        stack.callback(stop, proxy)
        url = f"http://127.0.0.1:{port}/mcp"
        clients = {}
        for channel in CHANNELS:
            directory = work / "exchange" / channel
            pointer = directory / "current.json"
            await wait_until(pointer.is_file, proxy)
            clients[channel] = client(stack, work, channel, channel)
            await wait_until((directory / "executor.lock").is_file, clients[channel])
            await asyncio.wait_for(query(url, channel), timeout=30)
        print("Stand ready", work, flush=True)
        if mode in ("baseline", "dispatch", "recovery"):
            folder_a = work / "exchange" / ALPHA
            sid = json.loads((folder_a / "current.json").read_text())["session"]
            await baseline(
                stack, work, url, clients[ALPHA], folder_a / sid, mode == "recovery"
            )
            if mode == "dispatch":
                check_dispatch(work, folder_a / sid)
                await check_operation(work, url)
        elif mode == "serve":
            for channel in CHANNELS:
                print(f"{url}?channel={channel}", flush=True)
            while True:
                if any(p.poll() is not None for p in [proxy, *clients.values()]):
                    raise RuntimeError("Stand process stopped")
                await asyncio.sleep(1)
        assert proxy.poll() is None and clients[BETA].poll() is None


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "mode", choices=["smoke", "baseline", "dispatch", "recovery", "serve"]
    )
    parser.add_argument("--proxy", type=Path, default=ROOT / "build/toolkit-proxy__26_12_7_0834.exe")
    parser.add_argument(
        "--candidate", action="store_true", help="Use pinned release EPF"
    )
    if not __debug__:
        parser.error("Assertions required")
    try:
        args = parser.parse_args()
        asyncio.run(run(args.mode, args.proxy.resolve(strict=True), args.candidate))
    except KeyboardInterrupt:
        print("Stopped")
