"""Crash only a child proxy on a dedicated stand with an already connected file-mode EPF."""
import argparse
import asyncio
import json
import subprocess
import sys
import time
import urllib.request
import uuid
from pathlib import Path

from verify import call, query


def health_snapshot(base):
    with urllib.request.urlopen(base + "/health", timeout=1) as response:
        return json.load(response)


async def verify(executable, stand, file_channel, port):
    exchange = stand / "exchange" / file_channel
    cfg = stand / "config.json"
    db = stand / "journal" / "operations.sqlite3"
    assert file_channel in json.loads(cfg.read_text(encoding="utf-8-sig"))["channels"]
    command = [str(executable), "-port", str(port), "-config", str(cfg), "-exchange", str(stand / "exchange"), "-journal-copy", str(db)]
    base = f"http://127.0.0.1:{port}"
    url = f"{base}/mcp?channel={file_channel}"
    def session():
        return json.loads((exchange / "current.json").read_text(encoding="utf-8"))["session"]
    def stop(proc):
        proc.terminate()
        proc.wait(8)
        proc.stderr.close()
    async def start(old_session):
        proc = await asyncio.to_thread(subprocess.Popen, command, stderr=subprocess.PIPE, creationflags=subprocess.CREATE_NO_WINDOW)
        try:
            for _ in range(200):
                if proc.poll() is not None:
                    raise RuntimeError(proc.stderr.read().decode(errors="replace"))
                try:
                    state = await asyncio.to_thread(health_snapshot, base)
                    sid = session()
                    if state["implementation"] == "toolkit-proxy-go" and sid != old_session:
                        return proc, sid
                except (OSError, ValueError):
                    pass
                await asyncio.sleep(.1)
            raise TimeoutError("file channel did not rotate")
        except BaseException:
            if proc.poll() is None:
                stop(proc)
            raise
    def live_args(key):
        return {"request_id": key, "code": "Результат = 6 * 7;", "wait_timeout_ms": 0}
    old = session() if (exchange / "current.json").exists() else None
    proc, sid = await start(old)
    try:
        await query(base+"/mcp",file_channel)
        key = uuid.uuid4().hex
        # No artificial delay inside 1C. Observe the actual executor marker, not just the submitted state.
        def crash_when_claimed():
            directory = exchange/sid
            deadline = time.monotonic() + 25
            while time.monotonic() < deadline:
                for marker in directory.glob("*.running"):
                    ident = marker.name.split(".")[0]
                    fence = directory / (ident+".fence.json")
                    if fence.is_file() and proc.poll() is None:
                        proc.terminate()
                        proc.wait(8)
                        return ident
                time.sleep(.002)
            raise TimeoutError("no fenced claim observed")
        watcher = asyncio.create_task(asyncio.to_thread(crash_when_claimed))
        accept = await call(url,"execute_code_operation",**live_args(key))
        assert accept.get("success") and accept.get("operation_id"), accept
        ident = await watcher
        assert accept["operation_id"] == ident
        proc.stderr.close()
        proc, new_sid = await start(sid)
        restored = await call(url,"execute_code_operation",**live_args(key))
        assert restored["operation_id"] == ident and restored["status"] == "unknown" and restored["error"] == "executor_restarted", restored
        assert not list((exchange/new_sid).glob(ident+".*"))
        assert (exchange/sid/"retired-current.json").is_file()
        await query(base+"/mcp",file_channel)
        print("Recovered fenced operation without replay; the remote EPF served a fresh query.", ident, flush=True)
    finally:
        if proc.poll() is None:
            stop(proc)


if __name__ == "__main__":
    if sys.argv[1:] == ["--local"]:
        from acceptance_local import acceptance
        asyncio.run(acceptance("unknown"))
        raise SystemExit
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("executable",type=Path)
    parser.add_argument("stand",type=Path)
    parser.add_argument("--port",required=True,type=int)
    parser.add_argument("--file-channel",required=True)
    a=parser.parse_args()
    asyncio.run(verify(a.executable.resolve(), a.stand.resolve(), a.file_channel,a.port))
