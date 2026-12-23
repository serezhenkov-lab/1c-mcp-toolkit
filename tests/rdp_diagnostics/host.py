"""One-shot diagnostic stand. No access to installed config or work databases."""
import argparse
import asyncio
import base64
from contextlib import ExitStack, asynccontextmanager
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import socket
import sqlite3
import subprocess
import time
import uuid

from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client
from mcp.shared.exceptions import McpError

ROOT = Path(__file__).resolve().parent
EXCHANGE = ROOT / "exchange"
JOURNAL = ROOT / "journal" / "operations.sqlite3"


def require(condition, reason):
    if not condition:
        raise RuntimeError(reason)


def record(step, **values):
    row = dict(step=step, utc=datetime.now(timezone.utc).isoformat(), **values)
    with (ROOT / "results.jsonl").open("a", encoding="utf-8") as file:
        print(json.dumps(row, ensure_ascii=False), file=file)
    print(step, flush=True)


def read(path):
    return json.loads(path.read_text(encoding="utf-8-sig"))


def write(path, value):
    tmp = path.with_suffix(".tmp")
    tmp.write_text(json.dumps(value), encoding="utf-8")
    for attempt in range(21):
        try:
            tmp.replace(path)
            return
        except PermissionError:
            if path.name != "summary.json" or attempt == 20:
                raise
            time.sleep(.1)


async def wait_for(check, seconds, processes):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        for p in processes:
            require(p.poll() is None, "A stand process stopped")
        if check():
            return
        await asyncio.sleep(.5)
    raise TimeoutError("Stand phase timed out. Check results.jsonl and the client log.")


def ticks(path):
    return path.stat().st_mtime_ns // 100 + 621355968000000000


def source(phase):
    path = ROOT / (phase + ".source")
    path.write_text(phase, encoding="ascii")
    return ticks(path)


def moved(phase, original):
    client = read(ROOT / (phase + ".json"))
    seen = [original, int(client["before"]), int(client["after"]), ticks(ROOT / (phase + ".moved"))]
    record("mtime_" + phase, ticks=seen, clientUtc=client["clientUtc"], unchanged=len(set(seen)) == 1)


def dispatches():
    con = sqlite3.connect(JOURNAL.as_uri() + "?mode=ro", uri=True)
    try:
        return con.execute("SELECT channel,state,tool,expires_at,cleaned FROM file_dispatch ORDER BY created").fetchall()
    finally:
        con.close()


@asynccontextmanager
async def exclusive_file(path, processes):
    import ctypes
    from ctypes import wintypes

    # Block only the selected stand file without changing permissions.
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    create = kernel.CreateFileW
    create.argtypes = [wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD, wintypes.LPVOID,
                       wintypes.DWORD, wintypes.DWORD, wintypes.HANDLE]
    create.restype = wintypes.HANDLE
    kernel.CloseHandle.argtypes = [wintypes.HANDLE]
    lock = None

    def hold():
        nonlocal lock
        lock = create(str(path), 0x80000000, 0, None, 3, 0, None)
        return lock != wintypes.HANDLE(-1).value

    await wait_for(hold, 15, processes)
    try:
        yield
    finally:
        kernel.CloseHandle(lock)


def long_query():
    digits = " ОБЪЕДИНИТЬ ВСЕ ".join(f"ВЫБРАТЬ {i} КАК Н" for i in range(10))
    sources = ", ".join(f"({digits}) КАК Т{i}" for i in range(1,8))
    return f"ВЫБРАТЬ СУММА(Т1.Н + Т7.Н) КАК Итог ИЗ {sources}"


async def hide_session(session, offline, ident):
    # RDP may expose the entry marker before 1C closes its handle.
    # Retry only the rename. Never resubmit a command or move a completed reply.
    end = time.monotonic() + 5
    while True:
        require((session / (ident + ".running")).is_file()
                and not (session / (ident + ".response.json")).exists(), "Missed start")
        try:
            session.rename(offline)
            return
        except PermissionError:
            if time.monotonic() >= end or offline.exists():
                raise
            await asyncio.sleep(.05)


async def delivery_faults(call, processes, channel, session):
    async with exclusive_file(channel / "executor.lock", processes):
        job = asyncio.create_task(call("100", "execute_query", {"query":"ВЫБРАТЬ 5 КАК Ожидание"}))
        await wait_for(lambda:any(session.glob("*.request.json")), 15, processes)
        request = next(session.glob("*.request.json"))
        data = read(request)
        await asyncio.sleep(3)
        require(read(request) == data and not list(session.glob(data["id"]+".entered-*")), "Unexpected start")
    result = await job
    require(result.get("data")==[{"Ожидание":5}] and len(list(session.glob(data["id"]+".entered-*")))==1,
            "Expected one delayed start")
    record("wait_before_start", expiry=data["expires_at"], entries=1)

    previous = set(session.glob("*.entered-*"))
    job = asyncio.create_task(call("100","execute_query",{"query":long_query()}))
    await wait_for(lambda:bool(set(session.glob("*.entered-*"))-previous), 40, processes)
    entry, = set(session.glob("*.entered-*"))-previous
    ident = entry.name.split(".")[0]
    offline = channel / "offline"
    pointer = channel / "current.json"
    hidden = channel / "paused-pointer"
    require((session / (ident+".running")).exists(), "Missed start")
    await hide_session(session, offline, ident)
    try:
        await asyncio.sleep(5)
        require(not job.done() and not (offline / (ident+".response.json")).exists(), "Response while offline")
        pointer.rename(hidden)
        offline.rename(session)
        receipt = session / (ident+".response.json")
        await wait_for(receipt.is_file, 35, processes)
        data = receipt.read_bytes()
        stamp = receipt.stat().st_mtime_ns
        await asyncio.sleep(3)
        require(data==receipt.read_bytes() and receipt.stat().st_mtime_ns==stamp, "Rewritten response")
    finally:
        if offline.exists():
            offline.rename(session)
        if hidden.exists():
            hidden.rename(pointer)
    result = await job
    require(result.get("data")==[{"Итог":90000000}], "Late reply missing")
    require(len(list(session.glob(ident+".entered-*")))==1, "Repeated entry")
    require(len(dispatches())==6 and all(r[1]=="finished" for r in dispatches()), "Review dispatch history")
    record("delivery_restored", entries=1, dispatches=dispatches())


def one_dispatch():
    con = sqlite3.connect(JOURNAL.as_uri() + "?mode=ro", uri=True)
    try:
        rows = con.execute("SELECT id,session,expires_at,state,receipt,cleaned FROM file_dispatch").fetchall()
        require(len(rows) == 1, "Expected exactly one dispatch")
        return rows[0]
    finally:
        con.close()


async def delayed_delivery(call, processes, phase, local, run_id):
    dynamic = phase == "dynamic"
    route = "101" if dynamic else "100"
    channel = EXCHANGE / ".registration/files/101" if dynamic else EXCHANGE / route

    async def visible():
        summary = await call("100", "list_channels")
        rows = [row for group in summary["groups"] for row in group["channels"]] + summary["ungrouped"]
        require(summary["success"] and any(r["name"] == "100" for r in rows), "Lost control route")
        return any(r["name"] == route and r["dynamic"] for r in rows)

    async def wait_visible(expected, timeout):
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            if await visible() == expected:
                return
            await asyncio.sleep(1)
        raise TimeoutError("Dynamic channel visibility did not change")

    if dynamic:
        await wait_visible(True, 150)
        await wait_for(lambda: (channel / "current.json").is_file(), 30, processes)
    pointer = channel / "current.json"
    session = channel / read(pointer)["session"]
    await wait_for(lambda: any((channel / "presence").glob("????????-*.json")), 60, processes)
    if dynamic:
        initial = await call(route, "get_channel_status")
        require(initial["dynamic"] and initial.get("database_id") and initial["session"] == session.name
                and initial["admission"] == "open" and not dispatches(), "Invalid dynamic registration")
        record("dynamic_registered", channel=route, session=session.name)
    before = phase == "before"
    expected = 0 if before else 1

    async def hold_until_timeout(job, ident):
        nonlocal original
        original = one_dispatch()[:3]
        require(original[:2] == (ident, session.name), "Wrong command or generation")
        record("held_" + phase, command=ident, expires=original[2])
        if not local:
            write(ROOT / "disconnect.json", {"id": run_id, "phase": phase})
            print("Disconnect the agreed RDP session now. Wait for reconnect_allowed.", flush=True)
        outcome = await job
        require(outcome.get("proxy_timeout"), "Expected the original proxy timeout")
        # The deadline and the next reconciliation tick can race.
        end = time.monotonic() + 8
        while True:
            status = await call(route, "get_channel_status")
            if status["admission"] in ("checking", "blocked"):
                break
            require(time.monotonic() < end, "Unresolved delivery still admits work")
            await asyncio.sleep(.2)
        row = one_dispatch()
        record("after_timeout", admission=status["admission"], recovery=status["recovery"]["reason"],
               awaiting=status["awaiting_result_count"], state=row[3])
        require(row[:3] == original and row[3:] == ("published", "", 0), "Dispatch replaced or lost")
        require(status["awaiting_result_count"] == 1 and (status["active"] or {}).get("command_id") == ident
                and status["recovery"]["retry_original"] is False, "Unresolved job not protected")
        if dynamic:
            await wait_visible(False, 85)
            require(one_dispatch() == row and dispatches()[0][0] == route,
                    "Lost original dispatch after registration expired")
            record("dynamic_expired", command=ident, session=session.name, state=row[3])
        if not local:
            # A disconnection can leave drive redirection alive. The PowerShell
            # client moves this file every time it sees it, independently of 1C.
            # Allow the operator to react to the console prompt without changing
            # the original deadline. Keep the full 22 s observation window.
            await asyncio.sleep(15)
            stamp = source("second")
            await asyncio.sleep(22)
            require((ROOT / "second.source").exists(), "Redirected drive still reachable or resumed early")
            record("reconnect_allowed")
            await wait_for(lambda: (ROOT / "second.json").is_file(), 240, processes)
            moved("second", stamp)

    original = checksum = None
    if before:
        async with exclusive_file(channel / "executor.lock", processes):
            job = asyncio.create_task(call(route, "execute_query", {"query": "ВЫБРАТЬ 6 КАК Ожидание"}))
            await wait_for(lambda: any(session.glob("*.request.json")), 15, processes)
            request, = session.glob("*.request.json")
            data = read(request)
            await hold_until_timeout(job, data["id"])
            require(read(request) == data and original[2] == data["expires_at"], "Expiry changed")
    else:
        job = asyncio.create_task(call(route, "execute_query", {"query": long_query()}))
        await wait_for(lambda: any(session.glob("*.entered-*")), 40, processes)
        marker, = session.glob("*.entered-*")
        ident = marker.name.split(".")[0]
        offline = channel / "offline"
        hidden = channel / "paused-pointer"
        await hide_session(session, offline, ident)
        try:
            require((offline / (ident+".running")).exists() and not list(offline.glob("*.response.json")),
                    "Missed the interval before the response")
            if local and dynamic:
                # Stop registration refresh only in the local rehearsal.
                async with exclusive_file(EXCHANGE / ".registration/probe.json", processes):
                    await hold_until_timeout(job, ident)
            else:
                await hold_until_timeout(job, ident)
            # Keep reconciliation paused until we can independently check the
            # actual response bytes, including any BOM and serialization details.
            pointer.rename(hidden)
            offline.rename(session)
            receipt = session / (ident+".response.json")
            await wait_for(receipt.is_file, 60, processes)
            raw = receipt.read_bytes()
            body = json.loads(raw.decode("utf-8-sig"))
            require(body["id"] == ident and body["success"] and body["data"] == [{"Итог": 90000000}],
                    "Wrong late response")
            checksum = "v1:" + base64.b64encode(hashlib.sha256(raw).digest()).decode("ascii")
            await asyncio.sleep(3)
            require(receipt.read_bytes() == raw, "Late receipt changed before acknowledgement")
        finally:
            if offline.exists():
                offline.rename(session)
            if hidden.exists():
                hidden.rename(pointer)

    await wait_for(lambda: one_dispatch()[5] == 1, 90, processes)
    row = one_dispatch()
    if dynamic:
        await wait_visible(True, 120)
    status = await call(route, "get_channel_status")
    if dynamic:
        require(status["dynamic"] and status["database_id"] == initial["database_id"]
                and status["channel"] == route and dispatches()[0][0] == route,
                "Dynamic route or database changed")
        record("dynamic_restored", channel=route, session=status["session"])
    markers = list(session.glob("*.entered-*"))
    require(len(markers) == expected and all(p.name.startswith(original[0]+".entered-") for p in markers),
            "Unexpected number of entries")
    require(row[:3] == original and row[3] == "finished" and row[4], "Late receipt not reconciled")
    require(before or checksum == row[4], "Recorded hash differs from the late response")
    require(status["admission"] == "open" and not status["restrictions"] and not status["active"]
            and status["session"] == session.name, "Check channel after recovery")
    record("late_delivery_" + phase, entries=len(markers), command=row[0], expires=row[2],
           state=row[3], receipt=row[4], verified_response=checksum is not None,
           admission=status["admission"], local=local)


async def baseline(call, processes):
    channel = EXCHANGE / "100"
    session = channel / read(channel / "current.json")["session"]
    await wait_for(lambda: any((channel / "presence").glob("????????-*.json")), 60, processes)
    for n, label, starts in [(1,"ЧасыВперед",0),(2,"ЧасыНазад",1),(3,"Граница",0),(4,"Контроль",1)]:
        before = set(session.glob("*.entered-*"))
        result = await call("100", "execute_query", {"query":f"ВЫБРАТЬ {n} КАК {label}"})
        entered = set(session.glob("*.entered-*")) - before
        record("baseline_" + str(n), entries=len(entered), success=result.get("success"))
        require(len(entered) == starts, "Unexpected entry count")
        if starts:
            require(result.get("data") == [{label:n}], "Unexpected query result")
        else:
            require("Срок задания истек" in str(result.get("error")), "Expected expiry before start")
    rows = dispatches()
    require(len(rows) == 4 and all(r[1]=="finished" for r in rows), "Check dispatch history")
    record("baseline_observed", dispatches=rows)
    await delivery_faults(call, processes, channel, session)


def receipts_complete():
    con = sqlite3.connect(JOURNAL.as_uri() + "?mode=ro", uri=True)
    try:
        return con.execute("SELECT count(*) FROM file_dispatch WHERE tool='execute_query' "
                           "AND state='finished' AND cleaned=1 AND ack_reaped=1").fetchone()[0] == 41
    finally:
        con.close()


async def measure_load(call, processes, variant):
    async def control():
        start = time.monotonic()
        result = await call("100", "execute_query", {"query": "ВЫБРАТЬ 42 КАК Ответ"})
        require(result.get("data") == [{"Ответ": 42}], "Check test clients")
        return round((time.monotonic()-start)*1000)

    await control()
    if variant in ("trace", "control"):
        for pause in (0, 4):
            for index in range(20):
                if pause:
                    await asyncio.sleep(pause)
                current = read(EXCHANGE / "100/current.json")["session"]
                folder = EXCHANGE / "100" / current
                start = time.monotonic()
                seen = {}
                job = asyncio.create_task(control())
                while not job.done():
                    for path in folder.iterdir():
                        ident, _, suffix = path.name.partition(".")
                        if suffix in ("request.json", "running", "fence.json", "response.json.tmp", "response.json"):
                            seen.setdefault(ident, {}).setdefault(suffix, round((time.monotonic()-start)*1000))
                    await asyncio.wait([job], timeout=.05)
                elapsed = await job
                record("timing", pause=pause, index=index, sdk_ms=elapsed, files=seen)
        if variant == "trace":
            await wait_for(lambda: (ROOT / "trace.json").exists(), 90, processes)
        await wait_for(receipts_complete, 90, processes)
        return
    await asyncio.sleep(10)
    (ROOT / "measure").touch()
    await wait_for(lambda: (ROOT / "io.json").exists(), 60, processes)
    sample = read(ROOT / "io.json")
    require(len(sample["before"]) == len(sample["after"]) == 2, "Two clients required")
    counts = [{k: b[k]-a[k] for k in ("read","write","other")}
              for a,b in zip(sample["before"],sample["after"])]
    record("load_" + variant, client_io=counts, elapsed_ms=sample["elapsed_ms"],
           query_ms=[await control() for _ in range(5)])


async def run(local, deadline, load, interrupt=None, external_client=False):
    deadline = deadline or bool(interrupt)
    manifest = read(ROOT / "manifest.json")
    for name, digest in manifest["files"].items():
        require(hashlib.sha256((ROOT / name).read_bytes()).hexdigest() == digest, "Bad hash " + name)
    require(not any((ROOT / p).exists() for p in ("journal", "exchange", "start.json", "stop")), "Use a fresh copy")
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    config = ROOT / "config.json"
    write(config, dict(port=port, channels=["100"], auto_register=not load,
                       monitor={"enabled": False}, mcp_discovery_channels=["100", "101"]))
    initial = config.read_bytes()
    run_id = uuid.uuid4().hex
    with ExitStack() as stack:
        processes = []
        executable = "probe-proxy.exe" if deadline else "proxy.exe"
        if load == "before":
            executable = "baseline.exe"
        require(executable in manifest["files"], "Build the test-only probe first")
        proxy = subprocess.Popen([ROOT / executable, "-config", config, "-exchange", EXCHANGE,
                                  "-journal-copy", JOURNAL], cwd=ROOT, creationflags=subprocess.CREATE_NO_WINDOW,
                                 env={**os.environ, "LOCALAPPDATA": str(ROOT)})
        processes.append(proxy)
        stack.callback(proxy.wait, 10)
        stack.callback(proxy.terminate)
        path = "100/current.json" if load == "before" else "100/presence/probe.json"
        await wait_for(lambda: (EXCHANGE / path).exists(), 25, processes)
        stamp = source("first")
        write(ROOT / "start.json", {"id": run_id, "local": local, "deadline":deadline, "load":load, "dynamic":interrupt == "dynamic"})
        record("ready_for_local_client" if local else "ready_for_rdp_client",
               proxy_version=manifest.get("proxy_version") if executable=="proxy.exe" else None,
               version="26.D20.Q22" if load=="before" else manifest["version"], executable=executable)
        if local and not external_client:
            output = stack.enter_context((ROOT / "client.log").open("wb"))
            client = subprocess.Popen(["pwsh.exe", "-NoProfile", "-File", ROOT / "client.ps1", "-LocalTest"],
                                      cwd=ROOT, creationflags=subprocess.CREATE_NO_WINDOW,
                                      stdout=output, stderr=subprocess.STDOUT)
            processes.append(client)
            stack.callback(client.wait, 25)
        stack.callback((ROOT / "stop").touch)
        await wait_for(lambda: (ROOT / "ready.json").is_file(), 300, processes)
        ready = read(ROOT / "ready.json")
        require(ready["id"] == run_id and ready["userChecked"] and ready["remote"] == (not local), "Wrong client")
        record("preflight", platform=ready["version"], remote=ready["remote"])
        moved("first", stamp)

        async def call(name, tool, args=None):
            url = f"http://127.0.0.1:{port}/mcp?channel={name}"
            async with streamablehttp_client(url) as (reader, writer, _):
                async with ClientSession(reader, writer) as session:
                    await session.initialize()
                    try:
                        reply = await asyncio.wait_for(session.call_tool(tool, args or {}), 210)
                    except McpError as exc:
                        if interrupt and tool == "execute_query" and "command timed out or cancelled: context deadline exceeded" in str(exc):
                            return {"proxy_timeout": True}
                        raise
                    require(not reply.isError, "MCP error " + tool)
                    return reply.structuredContent["result"]

        async def check_forms(phase):
            end = time.monotonic() + 100
            while time.monotonic() < end:
                summary = await call("100", "list_channels")
                if len(summary["groups"]) == 1 and summary["channel_count"] == 2:
                    rows = summary["groups"][0]["channels"]
                    if [(r["name"], r["dynamic"], r["session_count"]) for r in rows] == [
                        ("100", False, 2), ("101", True, 1)
                    ]:
                        a = await call("100", "get_channel_status")
                        b = await call("101", "get_channel_status")
                        clocks = [f["clock"] for s in (a, b) for f in s["instances"]
                                  if f["fresh"] and "clock_probe" in f["capabilities"]]
                        if len(clocks) == 2 and all(c["age_seconds"] is not None for c in clocks):
                            versions = sorted(f["epf_version"] for f in a["instances"] if f["fresh"])
                            require(versions == sorted(["26.D20.T41", manifest["version"]]), "Wrong mixed builds")
                            require([f["epf_version"] for f in b["instances"] if f["fresh"]] == [manifest["version"]],
                                    "Wrong dynamic client build")
                            if manifest.get("check_clock_request"):
                                require(all(s.get("proxy_build")==manifest["proxy_version"] for s in (a,b)),
                                        "Wrong proxy build")
                            require({"duplicate_instances","capability_not_advertised"} <= set(a["warnings"]), "Missing warnings")
                            require(a["channel"] == "100" and b["channel"] == "101", "Wrong routes")
                            record(phase, warnings=a["warnings"], clocks=clocks, counts=[2,1], versions=versions)
                            return b
                await asyncio.sleep(2)
            raise TimeoutError("No matching group, confirmations or clock probes")

        if load or deadline:
            if load:
                await measure_load(call, processes, load)
            elif interrupt:
                await delayed_delivery(call, processes, interrupt, local, run_id)
            else:
                await baseline(call, processes)
            require(config.read_bytes()==initial, "Config changed")
            return
        dynamic = await check_forms("before_first_command")
        if manifest.get("check_clock_request"):
            duplicate = await call("100", "request_clock_probe")
            require(duplicate.get("error") == "duplicate_instances", "Expected duplicate rejection")
            target = next(f for f in dynamic["instances"] if f["fresh"])
            started = time.monotonic()
            reply = await call("101", "request_clock_probe")
            elapsed = time.monotonic() - started
            require(reply.get("success") and reply["channel"] == "101" and reply["session"] == dynamic["session"],
                    "Clock probe failed or generation changed: " + str(reply.get("error")))
            fresh = [f for f in reply["instances"] if f["fresh"]]
            require(len(fresh)==1 and fresh[0]["instance"] == target["instance"], "Clock target changed")
            clock = fresh[0]["clock"]
            require(clock["age_seconds"] is not None and clock["age_seconds"] <= elapsed
                    and all("min_ms" in clock[key] for key in ("client", "server")), "No fresh clock response")
            record("requested_clock", duplicate=duplicate["error"], elapsed_ms=round(elapsed*1000), clock=clock)
        require(not dispatches(), "Discovery created jobs")
        for channel in ("100","101"):
            start = time.monotonic()
            result = await call(channel, "execute_query", {"query": f"ВЫБРАТЬ {channel} КАК Ответ"})
            require(result.get("data") == [{"Ответ":int(channel)}], "Unexpected control result")
            record("query_" + channel, elapsed_ms=round((time.monotonic()-start)*1000))
        await wait_for(lambda: len(dispatches()) == 2 and all(row[1]=="finished" for row in dispatches()), 30, processes)
        if local:
            # This checks only disappearance of the heartbeat directory, never RDP.
            folder = EXCHANGE / "100/presence"
            folder.rename(ROOT / "paused-presence")
            folder.write_text("test", encoding="ascii")
        else:
            write(ROOT / "disconnect.json", {"id": run_id, "phase": "signals"})
            print("Disconnect the agreed RDP session now. Wait for reconnect_allowed.", flush=True)
            disconnect_prompt = time.monotonic()
        end = time.monotonic()+360
        while time.monotonic()<end:
            row = await call("100", "get_channel_status")
            if row["presence"]["state"]=="stale":
                break
            await asyncio.sleep(2)
        else:
            raise TimeoutError("No stale observation")
        record("stale")
        if not local:
            await asyncio.sleep(max(0, disconnect_prompt + 30 - time.monotonic()))
            record("reconnect_allowed")
        if local:
            require(folder.read_text(encoding="ascii")=="test", "Stand marker changed")
            folder.unlink()
        stamp = source("second")
        await wait_for(lambda:(ROOT / "second.json").exists(), 240, processes)
        moved("second",stamp)
        await check_forms("after_recovery")
        require(config.read_bytes()==initial, "Config changed")
        rows=dispatches()
        require(sorted((r[0],r[1]) for r in rows)==[("100","finished"),("101","finished")], "Inspect journal")
        record("local_rehearsal_pass" if local else "rdp_signal_checks_pass", dispatches=rows)


async def supervised(args):
    task = asyncio.create_task(run(args.local_test, args.deadline, args.load, args.interrupt, True))
    try:
        while not task.done():
            await asyncio.wait([task], timeout=1)
            require(not (ROOT / "client.failed").exists(), "Suite client failed")
        await task
    finally:
        if not task.done():
            task.cancel()
            await asyncio.gather(task, return_exceptions=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--local-test", action="store_true")
    parser.add_argument("--suite-client", action="store_true", help=argparse.SUPPRESS)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--deadline", action="store_true", help="run test-only 60 second baseline")
    mode.add_argument("--interrupt", choices=["before", "after", "dynamic"], help="recover a single delivery after the MCP timeout")
    mode.add_argument("--load", choices=["before","after","trace","control"], help="idle load or TASK-059 series")
    args = parser.parse_args()
    asyncio.run(supervised(args) if args.suite_client else
                run(args.local_test, args.deadline, args.load, args.interrupt))
