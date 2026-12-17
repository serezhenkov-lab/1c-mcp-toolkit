"""Upgrade from two isolated legacy lanes. No executor or real commands."""

import asyncio
import json
import socket
import tempfile
import uuid
from contextlib import ExitStack
from pathlib import Path

from local_file_stand import ALPHA, BETA, ROOT, start_proxy, stop, wait_until
from package_local_rc import PROXY
from verify import call


async def run():
    if not __debug__:
        raise RuntimeError("Assertions required")
    with (
        tempfile.TemporaryDirectory(prefix="qa-legacy-") as folder,
        ExitStack() as stack,
    ):
        work = Path(folder)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        cfg = work / "config.json"
        cfg.write_text(json.dumps({"port": port, "channels": [ALPHA, BETA]}))

        def launch(exe):
            p = start_proxy(work, cfg, ROOT / exe, False)
            stack.callback(stop, p)
            return p

        old = launch("build/toolkit-proxy__26_12_7_0834.exe")
        for ch in [ALPHA, BETA]:
            await wait_until((work / "exchange" / ch / "current.json").is_file, old)
        stop(old)
        files = []
        for ch, tool, args in [
            (ALPHA, "execute_query", {"query": "ВЫБРАТЬ 1"}),
            (BETA, "execute_code", {"code": "Результат = 1;"}),
        ]:
            d = work / "exchange" / ch
            target = d / json.loads((d / "current.json").read_bytes())["session"]
            key = str(uuid.uuid4())
            f = target / (key + ".request.json")
            f.write_text(
                json.dumps(
                    {
                        "channel": ch,
                        "id": key,
                        "tool": tool,
                        "params": args,
                        "expires_at": "20000101000000",
                    }
                )
            )
            files.append((f, f.read_bytes()))
        new = launch(PROXY)
        await asyncio.sleep(3)
        assert new.poll() is None
        for ch in [ALPHA, BETA]:
            status = await call(
                f"http://127.0.0.1:{port}/mcp?channel={ch}", "get_channel_status"
            )
            print(ch, status["admission"], status["recovery"])
            assert status["admission"] == "blocked"
            assert status["recovery"]["reason"] == "file_dispatch_unresolved"
            assert status["recovery"]["retry_original"] is False
        assert all(p.read_bytes() == data for p, data in files)
        print("Both expired legacy requests preserved unchanged")


if __name__ == "__main__":
    asyncio.run(run())
