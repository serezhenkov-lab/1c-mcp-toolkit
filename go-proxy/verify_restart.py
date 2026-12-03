"""Restart the prototype on its dedicated acceptance stand, with the two EPFs open."""
import argparse
import asyncio
import json
import subprocess
import time
import urllib.request
import uuid
from pathlib import Path

from verify import call, journal_check, query


def json_file(path):
    return json.loads(path.read_text(encoding="utf-8-sig"))


async def run(exe, stand, port, journal=None):
    exchange = stand / "exchange"
    journal = journal or stand / "journal"
    channel = exchange / "core-file"
    pointer = channel / "current.json"
    before = json_file(pointer)["session"]
    args = [str(exe), "-port", str(port), "-http-channel", "core-http",
            "-file-channel", "core-file", "-exchange", str(exchange),
            "-journal-copy", str(journal / "operations.sqlite3")]
    base = f"http://127.0.0.1:{port}"
    def start():
        return subprocess.Popen(args, stderr=subprocess.PIPE, creationflags=subprocess.CREATE_NO_WINDOW)

    process = start()
    try:
        deadline = time.monotonic() + 12
        while time.monotonic() < deadline:
            if process.poll() is not None:
                raise RuntimeError(process.stderr.read().decode(errors="replace"))
            try:
                with urllib.request.urlopen(base + "/health", timeout=1) as resp:
                    if json.load(resp)["implementation"] == "toolkit-proxy-go":
                        break
            except OSError:
                await asyncio.sleep(.1)
        else:
            raise TimeoutError("health")
        after = json_file(pointer)["session"]
        assert before != after and not (channel / before / "session.json").exists()
        print("New proxy PID", process.pid, "file sessions", before, after, flush=True)
        await asyncio.gather(query(base+"/mcp","core-http"), query(base+"/mcp","core-file"))
        await journal_check(base+"/mcp", journal)

        # Stop only this child, only after its own marker has been claimed by the EPF.
        session = channel / after
        marker = uuid.uuid4().hex
        request = asyncio.create_task(call(base+"/mcp?channel=core-file", "execute_query",
            query="ВЫБРАТЬ &Метка КАК Ответ", params={"Метка":marker}))
        deadline = time.monotonic() + 55
        while time.monotonic() < deadline:
            if request.done():
                raise RuntimeError("Query finished before the crash was injected")
            for running in session.glob("*.running"):
                try:
                    wire = json_file(running)
                except (OSError,ValueError):
                    continue
                if wire["params"].get("params") == {"Метка":marker}:
                    process.kill()
                    process.wait(5)
                    break
            else:
                await asyncio.sleep(.003)
                continue
            break
        else:
            raise TimeoutError("1C did not claim the test request")
        try:
            await asyncio.wait_for(request, 10)
        except Exception:
            pass  # MCP disconnect is expected. The file is the executor's independent receipt.
        ident = wire["id"]
        response = session / (ident+".response.json")
        deadline = time.monotonic() + 25
        while not response.exists() and time.monotonic() < deadline:
            await asyncio.sleep(.1)
        actual = json_file(response)
        assert actual["id"] == ident and actual["success"] and actual["data"] == [{"Ответ":marker}]
        assert running.exists()
        process.stderr.close()
        process = start()
        deadline = time.monotonic() + 12
        while time.monotonic() < deadline and process.poll() is None:
            try:
                with urllib.request.urlopen(base + "/health", timeout=1) as resp:
                    health = json.load(resp)
                if health.get("file_channel") == "blocked":
                    break
            except OSError:
                pass
            await asyncio.sleep(.1)
        else:
            raise RuntimeError("Expected HTTP service with a blocked file channel")
        blocked = await call(base+"/mcp?channel=core-file", "execute_query", query="ВЫБРАТЬ 1")
        assert blocked == {"success": False, "error": "file_channel_blocked"}
        await query(base+"/mcp", "core-http")
        await journal_check(base+"/mcp", journal)
        assert json_file(pointer)["session"] == after and not list(session.glob("*.request.json"))
        print("Crash after claim; original EPF receipt verified; file delivery blocked; HTTP and journal available; no replay.", ident, marker, flush=True)
    finally:
        if process.poll() is None:
            process.terminate()
            process.wait(8)


if __name__ == "__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("stand", type=Path, help="Dedicated test directory with exchange, journal and both EPFs connected")
    parser.add_argument("--port",type=int,default=33604)
    parser.add_argument("--journal-directory", type=Path)
    args=parser.parse_args()
    exe=Path(__file__).resolve().parents[1]/"build"/"toolkit-proxy.exe"
    asyncio.run(run(exe,args.stand.resolve(),args.port,args.journal_directory))
