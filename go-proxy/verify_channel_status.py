"""Local TASK-027 test. Starts private processes and seeds one offline loss."""

import asyncio
import hashlib
import json
import os
import shutil
import socket
import sqlite3
import subprocess
import tempfile
import time
import uuid
from contextlib import ExitStack, closing
from pathlib import Path
from urllib.request import urlopen

import win32file
from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client

from local_file_stand import (
    ALPHA,
    BETA,
    CHANNELS,
    ROOT,
    caller,
    client,
    stop,
    wait_until,
)
from package_local_rc import EPF, PROXY
from verify import call, query

BIN = ROOT / ".local/task027"
SECRET = "qa027-secret-" + uuid.uuid4().hex


def start(work, log):
    return subprocess.Popen(
        [
            PROXY,
            "-config",
            work / "config.json",
            "-exchange",
            work / "exchange",
            "-journal-copy",
            work / "journal/operations.sqlite3",
            "-local-file-recovery",
            "-local-review",
        ],
        cwd=work,
        stderr=log,
        creationflags=subprocess.CREATE_NO_WINDOW,
        env={**os.environ, "HEALTH_INCLUDE_CHANNEL_DETAILS": "false"},
    )


def http(url):
    with urlopen(url, timeout=1) as response:
        return json.load(response)


def review(proxy, q):
    p = subprocess.run(
        [BIN / "review.exe", "-pid", str(proxy.pid)],
        check=False,
        input=json.dumps(q),
        capture_output=True,
        text=True,
        timeout=6,
        creationflags=subprocess.CREATE_NO_WINDOW,
    )
    print("review", p.stdout.strip(), p.stderr.strip())
    assert not p.returncode or "review rejected:" in p.stderr, p.stderr
    return p.returncode == 0


def seed(work):
    # Private, stopped proxy only. No real business code or server execution.
    folder = work / "exchange" / ALPHA
    sid = json.loads((folder / "current.json").read_bytes())["session"]
    ident = str(uuid.uuid4())
    request = json.dumps(
        {
            "id": ident,
            "channel": ALPHA,
            "tool": "execute_code",
            "params": {"code": SECRET},
            "expires_at": "20000101000000",
        }
    ).encode()
    (folder / sid / (ident + ".running")).write_bytes(request)
    (folder / sid / (ident + ".fence.json")).write_text(
        json.dumps({"id": ident, "version": 1, "session": sid, "channel": ALPHA})
    )
    with closing(sqlite3.connect(work / "journal/operations.sqlite3")) as db:
        db.execute(
            "INSERT INTO operations (id,channel,request_key,fingerprint,tool,state,created,updated) VALUES (?,?,?,?,'execute_code','running',unixepoch(),unixepoch())",
            (
                ident,
                ALPHA,
                SECRET,
                hashlib.sha256(
                    json.dumps(
                        {
                            "params": {"code": SECRET, "execution_context": "server"},
                            "tool": "execute_code",
                        },
                        separators=(",", ":"),
                    ).encode()
                ).hexdigest(),
            ),
        )
        db.execute(
            """INSERT INTO file_dispatch(channel,session,id,role,tool,risk,operation_id,fingerprint,expires_at,state,created,updated)
   VALUES(?,?,?,'active','execute_code','code',?,?,'20000101000000','published',unixepoch()-200,unixepoch()-200)""",
            (ALPHA, sid, ident, ident, hashlib.sha256(request).hexdigest()),
        )
        db.commit()
    return ident, sid


async def run():
    with tempfile.TemporaryDirectory(prefix="qa027-") as temp, ExitStack() as stack:
        work = Path(temp)
        shutil.copyfile(ROOT / "build" / EPF, work / "Toolkit.epf")
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        (work / "config.json").write_text(
            json.dumps({"port": port, "channels": CHANNELS})
        )
        log = stack.enter_context((work / "events.log").open("wb"))
        base = f"http://127.0.0.1:{port}"
        mcp = base + "/mcp"
        endpoint = mcp + "?channel=" + ALPHA
        proxy = start(work, log)
        stack.callback(stop, proxy)
        folder = work / "exchange" / ALPHA
        for name in CHANNELS:
            await wait_until((work / "exchange" / name / "current.json").is_file, proxy)
        await asyncio.sleep(0.5)
        stop(proxy)
        ident, sid = seed(work)
        proxy = start(work, log)
        stack.callback(stop, proxy)
        await asyncio.sleep(1)
        async with (
            streamablehttp_client(endpoint) as (reader, writer, _),
            ClientSession(reader, writer) as session,
        ):
            await session.initialize()
            names = {t.name for t in (await session.list_tools()).tools}
            assert "get_channel_status" in names and not any(
                "force" in n or "review" in n for n in names
            )

            async def quick(tool, **args):
                start_at = time.perf_counter()
                result = await asyncio.wait_for(session.call_tool(tool, args), 1)
                print(tool, round(1000 * (time.perf_counter() - start_at), 2), "ms")
                return result.structuredContent["result"]

            status = await quick("get_channel_status")
            print("status", status["admission"], status["recovery"]["reason"])
            assert (
                status["admission"] == "blocked"
                and status["recovery"]["command_id"] == ident
            )
            assert (await quick("get_channel_status", channel=BETA))["success"] is False
            assert (await quick("get_operation", operation_id=ident))[
                "status"
            ] == "unknown"
            assert (await quick("execute_query", query="ВЫБРАТЬ 1")) == {
                "success": False,
                "error": "file_channel_blocked",
            }
            assert (await call(endpoint, "get_channel_status"))["recovery"][
                "command_id"
            ] == ident
            other = await call(mcp + "?channel=" + BETA, "get_channel_status")
            assert other["admission"] == "open" and ident not in str(other)
            health = http(base + "/health")
            assert (
                health["status"] == "healthy"
                and health["file_channel"] == "blocked"
                and ALPHA not in str(health)
            )
            assert (
                http(base + "/1c/status?channel=" + ALPHA)["decision_version"]
                == status["decision_version"]
            )
            async with (
                streamablehttp_client(mcp + "?channel=http-only") as (r, w, _),
                ClientSession(r, w) as remote,
            ):
                await remote.initialize()
                assert "get_channel_status" not in {
                    t.name for t in (await remote.list_tools()).tools
                }
                await asyncio.sleep(0.2)
            beta = client(stack, work, BETA, "beta")
            await asyncio.wait_for(query(mcp, BETA), 30)
            assert beta.poll() is None
            q = {
                "channel": ALPHA,
                "session": sid,
                "command_id": ident,
                "generation": status["generation"],
                "decision_version": status["decision_version"],
                "check_number": 27001,
                "session_stopped": True,
                "jobs_stopped": True,
                "data_checked": True,
            }
            for bad in (
                {"decision_version": 1},
                {"command_id": str(uuid.uuid4())},
                {"data_checked": False},
                {"channel": BETA},
            ):
                assert not review(proxy, {**q, **bad})
            handle = win32file.CreateFile(
                str(folder / "executor.lock"), 0xC0000000, 1, None, 3, 0, None
            )
            try:
                assert not review(proxy, q)
            finally:
                handle.Close()
            assert review(proxy, q)
            assert not review(proxy, q)
            assert (await quick("get_operation", operation_id=ident))[
                "status"
            ] == "unknown"
            assert (await quick("get_channel_status"))["admission"] == "open"
            duplicate = await quick(
                "execute_code_operation",
                request_id=SECRET,
                code=SECRET,
                execution_context="server",
                wait_timeout_ms=0,
            )
            assert (
                duplicate["operation_id"] == ident and duplicate["status"] == "unknown"
            )
            assert not list(folder.glob("*/*.request.json"))
            with caller(endpoint, "ВЫБРАТЬ 2 КАК Ответ"):
                await wait_until(
                    lambda: (
                        http(base + "/1c/status?channel=" + ALPHA)[
                            "awaiting_result_count"
                        ]
                        == 1
                    ),
                    proxy,
                )
                with caller(endpoint, "ВЫБРАТЬ 3 КАК Ответ"):
                    await wait_until(
                        lambda: (
                            http(base + "/1c/status?channel=" + ALPHA)["queued_count"]
                            == 1
                        ),
                        proxy,
                    )
                    occupied = await quick("get_channel_status")
                    assert (
                        occupied["queued_count"] == 1
                        and occupied["active"]["stage"] == "published"
                    )
                    assert (await quick("get_operation", operation_id=ident))[
                        "status"
                    ] == "unknown"
                    app = client(stack, work, ALPHA, "alpha")
                    await asyncio.wait_for(query(mcp, ALPHA), 30)
                    assert app.poll() is None
        with closing(
            sqlite3.connect(
                (work / "journal/operations.sqlite3").as_uri() + "?mode=ro", uri=True
            )
        ) as db:
            rows = db.execute("SELECT * FROM file_review").fetchall()
            events = db.execute("SELECT * FROM file_decision").fetchall()
            assert (
                len(rows) == 1 and rows[0][2] == ident and rows[0][5].startswith("S-1-")
            )
            assert db.execute(
                "SELECT state FROM file_dispatch WHERE id=?", (ident,)
            ).fetchone() == ("unknown",)
            assert db.execute(
                "SELECT count(*) FROM file_dispatch WHERE tool='execute_code'"
            ).fetchone() == (1,)
            assert {row[-1] for row in events} >= {"delivery_unknown", "reviewed"}
        assert SECRET not in str(
            [status, health, rows, events, (work / "events.log").read_text()]
        )
        print("PASS: diagnostics, isolated review, audit, two live 1C clients")


if __name__ == "__main__":
    asyncio.run(run())
