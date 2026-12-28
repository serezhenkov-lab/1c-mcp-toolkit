"""Restart then close only a new Windows MVPTester copy. No external endpoint accepted."""
import argparse
import asyncio
import ctypes
from ctypes import wintypes
from contextlib import ExitStack, closing
from datetime import timedelta
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
import time
from uuid import uuid4

import win32api
import win32con
import win32job
from mcp import ClientSession
from mcp.client.sse import sse_client
from mcp.client.streamable_http import streamablehttp_client

from catalog_stand import free_port, ready
from channel_stand import CLIENT, FIXTURE, FIXTURE_HASH, ROOT, checked_copy
from local_file_stand import stop
from verify_tools import assert_catalog


# Reading another process's module list races with its shutdown. Ask
# Windows for the executable path with limited query rights instead.
image_name = ctypes.WinDLL("kernel32", use_last_error=True).QueryFullProcessImageNameW
image_name.argtypes = (wintypes.HANDLE, wintypes.DWORD, wintypes.LPWSTR, ctypes.POINTER(wintypes.DWORD))
image_name.restype = wintypes.BOOL


def job_clients(job):
    found = []
    for pid in win32job.QueryInformationJobObject(job, win32job.JobObjectBasicProcessIdList):
        try:
            proc = win32api.OpenProcess(win32con.PROCESS_QUERY_LIMITED_INFORMATION, False, pid)
        except win32api.error as exc:
            if exc.winerror == 87:  # process exited during enumeration
                continue
            raise
        try:
            path = ctypes.create_unicode_buffer(32768)
            size = wintypes.DWORD(len(path))
            if not image_name(int(proc), 0, path, ctypes.byref(size)):
                code = ctypes.get_last_error()
                if pid not in win32job.QueryInformationJobObject(job, win32job.JobObjectBasicProcessIdList):
                    continue
                raise ctypes.WinError(code)
            if Path(path.value) == CLIENT:
                found.append(pid)
        finally:
            proc.Close()
    return found


def discard_launch_files(work):
    # This stand never starts the returned cold-start script. Its one-use
    # parameters and launcher must not remain alongside the test report.
    if work.parent != (ROOT / ".local").resolve() or work.is_symlink() or work.resolve() != work:
        raise RuntimeError("Unexpected stand directory")
    for mask in ("cold_*_params.json", "cold_*_launch.ps1"):
        for file in work.glob(mask):
            if file.is_file() and not file.is_symlink() and file.resolve().parent == work:
                file.unlink()


def serve_python_test_proxy():
    """Instrument the existing queue in this disposable child only."""
    import uvicorn
    from onec_mcp_toolkit_proxy.command_queue import channel_command_queue as queue

    event_file = Path(os.environ["LOCALAPPDATA"]) / "dispatch.log"
    take, finish = queue.get_next_command, queue.set_result

    async def on_dispatch(*args, **kwargs):
        command = await take(*args, **kwargs)
        if command is not None:
            with event_file.open("a", encoding="utf-8") as events:
                print(command.id, command.tool, file=events)
        return command

    async def on_result(command_id, result):
        accepted = await finish(command_id, result)
        if accepted:
            with event_file.open("a", encoding="utf-8") as events:
                print(command_id, "received", file=events)
        return accepted

    queue.get_next_command = on_dispatch
    queue.set_result = on_result
    uvicorn.run("onec_mcp_toolkit_proxy.server:app", host="127.0.0.1", port=int(os.environ["PORT"]), http="h11")


async def check_embedded(port, job):
    """Check the listener belongs to this test job before each new MCP session."""
    import httpx
    live = job_clients(job)
    assert len(live) == 1
    async with httpx.AsyncClient(trust_env=False, timeout=3) as hc:
        for _ in range(60):
            try:
                health = await hc.get(f"http://127.0.0.1:{port}/health")
                if health.status_code == 200:
                    break
            except httpx.ConnectError:
                pass
            await asyncio.sleep(.5)
        else:
            raise TimeoutError("Local EPF did not start")
    subprocess.run(["pwsh", "-NoProfile", "-NonInteractive", "-Command",
                    f"$s=@(Get-NetTCPConnection -State Listen -LocalPort {port} -ErrorAction Stop); "
                    f"if ($s.Count -ne 1 -or $s[0].OwningProcess -ne {live[0]} -or "
                    "$s[0].LocalAddress -ne '127.0.0.1') { throw 'Unexpected listener' }"],
                   timeout=20, check=True, creationflags=subprocess.CREATE_NO_WINDOW)
    async with httpx.AsyncClient(trust_env=False, timeout=10) as hc:
        for headers in ({}, {"Authorization": "Bearer " + uuid4().hex}):
            probe = await hc.post(f"http://127.0.0.1:{port}/mcp", headers=headers,
                                  json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
            assert probe.status_code == 401, f"Unauthorized probe: {probe.status_code}"
    print("Listener on loopback belongs to one test client, missing/wrong Bearer rejected", flush=True)


async def run(args):
    if not __debug__:
        raise ValueError("Keep checks enabled")
    epf = args.epf.resolve(strict=True) if args.epf else None
    exe = args.exe.resolve(strict=True) if args.exe else None
    local = (ROOT / ".local").resolve(strict=True)
    if not all(f.is_file() and f.is_relative_to(local) for f in (exe, epf) if f is not None):
        raise ValueError("Only isolated artifacts under .local")
    work = Path(tempfile.mkdtemp(dir=local, prefix="catalog-session-"))
    embedded = args.route == "embedded"
    product = "EPF" if embedded else "Python" if args.python else "GoProxy"
    print(work.name, product, args.route, "SSE" if args.sse else "Streamable HTTP", flush=True)
    for name in ("qa1", "qa2"):
        (work / name).mkdir()
        checked_copy(FIXTURE, work / name / "1Cv8.1CD", FIXTURE_HASH)
    env = dict(os.environ, NO_PROXY="127.0.0.1,localhost", TEMP=str(work), TMP=str(work), LOCALAPPDATA=str(work))
    bearer = uuid4().hex if embedded else None
    subprocess.run(["pwsh", "-NoProfile", "-File", Path(__file__).with_name("channel_preflight.ps1"),
                    "-Stand", work, *(["-EmbeddedLoopback"] if embedded else [])],
                   input=(bearer + "\n").encode("ascii") if embedded else None,
                   check=True, env=env, creationflags=subprocess.CREATE_NO_WINDOW)
    port = free_port()
    user = "MVPTester"
    if args.project_smoke:
        # Never read an existing registry. The adapter creates a synthetic
        # file in this run's fresh directory and uses the actual Go selector.
        selected = json.loads(subprocess.check_output(
            ["go", "run", "./testdata/embedded_stand", work.name, str(port), CLIENT.parent],
            cwd=ROOT / "go-proxy", env=dict(os.environ, GOPROXY="off", GOTOOLCHAIN="local"), timeout=90))
        assert selected == dict(mode="embedded", port=port, user=user, auth="password",
                                build=str(work / "qa2"), builder=user, bin=str(CLIENT.parent))
        user = selected["user"]
        print("Isolated project alias selected the test database over the build default", flush=True)
        if args.harness_build:
            builder, source = (p.resolve(strict=True) for p in args.harness_build)
            if (builder.name != "epf-build.ps1" or not builder.is_file() or len(builder.drive) != 2 or
                    source.name != "MCPToolkit.xml" or not source.is_file() or not source.is_relative_to(local)):
                raise ValueError("Expected a local Harness build script and an isolated Toolkit dump")
            epf = work / "Toolkit.epf"
            subprocess.run(["powershell.exe", "-NoProfile", "-NonInteractive", "-File", builder,
                            "-V8Path", selected["bin"], "-InfoBasePath", selected["build"],
                            "-UserName", selected["builder"], "-SourceFile", source, "-OutputFile", epf],
                           cwd=work, env=env, check=True, timeout=300)
            assert epf.resolve(strict=True) == epf and epf.stat().st_size
    cfg = work / "config.json"
    cfg.write_text(json.dumps(dict(port=port, channels=[], auto_register=True)), encoding="utf-8")
    channel = "pilot-" + uuid4().hex[:12]
    base = f"http://127.0.0.1:{port}"
    endpoint = f"{base}/mcp" if embedded else f"{base}/mcp?channel={channel}"
    address = base if args.route == "http" else "file://" + str(work / "exchange")
    os.environ["NO_PROXY"] = env["NO_PROXY"]
    transport = sse_client if args.sse else streamablehttp_client
    with ExitStack() as stack:
        stack.callback(discard_launch_files, work)
        if embedded:
            startup_params = f"startup;mode=embedded;port={port};auth=password"
            if args.project_smoke:
                startup_params = "startup;mode={mode};port={port};auth={auth}".format(**selected)
        else:
            startup_params = f"startup;mode=proxy;url={address};channel={channel};auth=password"
            # No response body, launcher, password or command line in the report.
            proxy_env = env.copy()
            proxy_command = [exe, "-config", cfg, "-exchange", work / "exchange",
                             "-journal-copy", work / "journal/operations.sqlite3"]
            if args.python:
                for key in ("FILE_BRIDGE_ROOT", "FILE_BRIDGE_CHANNELS", "PYTHONPATH"):
                    proxy_env.pop(key, None)
                proxy_env.update(RESPONSE_FORMAT="json", PORT=str(port), TIMEOUT="12",
                                 OPERATION_JOURNAL_DIR=str(work / "journal"))
                if args.route == "file":
                    proxy_env.update(FILE_BRIDGE_ROOT=str(work / "exchange"), FILE_BRIDGE_CHANNELS=channel)
                proxy_command = [sys.executable, "-B", "-c", "import sys; sys.path.insert(0, 'go-proxy'); "
                                 "from session_stand import serve_python_test_proxy; serve_python_test_proxy()"]
            proxy = subprocess.Popen(proxy_command, cwd=ROOT if args.python else work, env=proxy_env,
                                     creationflags=subprocess.CREATE_NO_WINDOW,
                                     stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            stack.callback(stop, proxy)
            await ready(port, proxy)
        job = win32job.CreateJobObject(None, "Local\\Toolkit-" + uuid4().hex)
        stack.callback(job.Close)
        limits = win32job.QueryInformationJobObject(job, win32job.JobObjectExtendedLimitInformation)
        limits["BasicLimitInformation"]["LimitFlags"] |= win32job.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
        win32job.SetInformationJobObject(job, win32job.JobObjectExtendedLimitInformation, limits)
        startup = subprocess.STARTUPINFO()
        startup.dwFlags |= subprocess.STARTF_USESHOWWINDOW
        startup.wShowWindow = win32con.SW_HIDE
        child = subprocess.Popen([
            CLIENT, "ENTERPRISE", "/F", work / "qa1", "/N", user, "/Execute", epf, "/C",
            startup_params,
            "/DisableStartupDialogs", "/DisableStartupMessages", "/Out", work / "test.log",
        ], cwd=work, env=env, startupinfo=startup)
        stack.callback(stop, child)
        handle = win32api.OpenProcess(win32con.PROCESS_SET_QUOTA | win32con.PROCESS_TERMINATE, False, child.pid)
        try:
            win32job.AssignProcessToJobObject(job, handle)
        finally:
            handle.Close()
        assert job_clients(job) == [child.pid]

        async def command(client, name, **params):
            assert embedded or proxy.poll() is None
            reply = await client.call_tool(name, params)
            assert not reply.isError, name
            if embedded and name in ("close_1c_session", "restart_1c_session"):
                assert reply.content[0].text and not reply.content[0].text.startswith("Error")
                return
            body = json.loads(reply.content[0].text)
            payload = reply.structuredContent or body
            out = payload.get("result", payload)
            if not args.python and not embedded:
                assert reply.structuredContent and out == body, name
            if not out.get("success"):
                # Keep diagnostic messages containing paths or launch data private.
                message = str(out.get("error", ""))
                category = next((x for x in ("consumer_changed","session","channel","user","password",
                                              "file","timeout","approval","парол","пользовател","доступ")
                                 if x in message.lower()), "other")
                raise RuntimeError(f"{name} returned failure ({category})")
            return out

        database = None
        for phase in ("restart", "close"):
            if embedded:
                await check_embedded(port, job)
            deadline = time.monotonic() + 65
            while True:
                if time.monotonic() > deadline:
                    raise TimeoutError("No unique, registered form")
                headers = {"Authorization": "Bearer " + bearer} if embedded else None
                async with transport(endpoint, headers=headers) as streams:
                    async with ClientSession(*streams[:2], read_timeout_seconds=timedelta(seconds=190)) as client:
                        await client.initialize()
                        if embedded:
                            published = {t.name for t in (await client.list_tools()).tools}
                            assert {"restart_1c_session", "close_1c_session", "execute_query"} <= published
                        else:
                            state = await command(client, "get_channel_status")
                            registered = (state.get("registration") in ("legacy", "configured") if args.python else
                                          state.get("session_count") == 1 and state.get("database_id"))
                            if not registered or state.get("transport") != args.route:
                                await asyncio.sleep(1)
                                continue
                            assert state["channel"] == channel
                            if args.python:
                                # Legacy Python has no database ID. The dedicated proxy,
                                # fresh channel and Windows job identify the test instance.
                                await asyncio.sleep(5)
                                published = {tool.name for tool in (await client.list_tools()).tools}
                                assert {"restart_1c_session", "close_1c_session", "execute_query"} <= published
                            else:
                                if database is None:
                                    database = state["database_id"]
                                assert database == state["database_id"]
                                await asyncio.sleep(2)
                                assert_catalog((await client.list_tools()).tools, args.route)
                        live = job_clients(job)
                        assert len(live) == 1 and (live == [child.pid]) == (phase == "restart")
                        if embedded:
                            identity = await command(client, "execute_code", execution_context="server", code=(
                                'У = ПользователиИнформационнойБазы.ТекущийПользователь(); '
                                'Результат = У.Имя = "MVPTester" '
                                'И Не У.ЗащитаОтОпасныхДействий.ПредупреждатьОбОпасныхДействиях '
                                'И ХранилищеОбщихНастроек.Загрузить("MCPToolkit","EmbeddedStand") '
                                f'= "{work.name}";'))
                            assert identity.get("data") in (True, "true"), "Wrong database or owner"
                            print(phase, "same isolated database, MVPTester warning off", flush=True)
                        check = await command(client, "execute_query", query="ВЫБРАТЬ 42 КАК Ответ")
                        assert check["data"] == [{"Ответ": 42}]
                        print(phase, "single verified client and result 42", flush=True)
                        result = await command(client, phase + "_1c_session")
                        if not embedded:
                            assert result.get("data")
                        print(phase, "positive response", flush=True)
                        break
            for _ in range(100):
                await asyncio.sleep(.25)
                # A terminating client can remain in the job for a moment
                # after Windows stops answering image queries. Only count
                # a transition after a complete, successful enumeration.
                try:
                    current = job_clients(job)
                except (PermissionError, win32api.error) as error:
                    if error.winerror != 5:
                        raise
                    continue
                if phase == "restart" and child.poll() is not None and len(current) == 1 and child.pid not in current:
                    break
                if phase == "close" and not current:
                    break
            else:
                raise AssertionError(phase + " process transition not confirmed")
            print(phase, "PID transition confirmed", flush=True)
        await asyncio.sleep(2)
        assert job_clients(job) == []
        if embedded:
            print("PASS: two confirmed embedded controls and two queries, no proxy counters", flush=True)
            return
        expected = ["execute_query", "restart_1c_session", "execute_query", "close_1c_session"]
        if args.python:
            events = [line.split() for line in (work / "dispatch.log").read_text(encoding="utf-8").splitlines()]
            assert len(events) == 8 and len({row[0] for row in events}) == 4
            for (issued, tool), (ack, status), name in zip(events[::2], events[1::2], expected, strict=True):
                assert tool == name and issued == ack and status == "received"
            print("PASS: four distinct Python jobs with one dispatch and one result each", flush=True)
            return
        history = work / f"1C-MCP-Toolkit-monitor-{port}" / "calls.sqlite3"
        with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
            records = [json.loads(x[0]) for x in db.execute("SELECT record FROM calls WHERE tool IN "
                       "('restart_1c_session','close_1c_session','execute_query') ORDER BY rowid")]
            assert [r["Tool"] for r in records] == expected
            assert len({r["Job"] for r in records if r["Job"]}) == 4
            assert all(r["Order"].count("dispatched") == r["Order"].count("received") == 1
                       and r["Receipt"] and r["Outcome"] == "success" for r in records)
        print("PASS: 2 queries, restart, close, four distinct jobs with one dispatch each", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("route", choices=("http", "file", "embedded"))
    proxy_kind = parser.add_mutually_exclusive_group()
    proxy_kind.add_argument("--exe", type=Path)
    proxy_kind.add_argument("--python", action="store_true")
    artifact = parser.add_mutually_exclusive_group(required=True)
    artifact.add_argument("--epf", type=Path)
    artifact.add_argument("--harness-build", nargs=2, type=Path, metavar=("EPF_BUILD_PS1", "SOURCE_XML"),
                          help="Build a new EPF on the project's second database before the embedded smoke")
    parser.add_argument("--sse", action="store_true")
    parser.add_argument("--project-smoke", action="store_true",
                        help="Resolve a synthetic .v8-project.json with the Go adapter (embedded only)")
    args = parser.parse_args()
    if args.project_smoke and args.route != "embedded":
        parser.error("--project-smoke requires the embedded route")
    if args.harness_build and not args.project_smoke:
        parser.error("--harness-build requires --project-smoke")
    if bool(args.python or args.exe) != (args.route != "embedded"):
        parser.error("Use --python or --exe only with http or file")
    asyncio.run(run(args))
