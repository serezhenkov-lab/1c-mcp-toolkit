"""Read-only query and reference checks. Always use fresh, pinned demo copies."""

import argparse
import asyncio
from contextlib import ExitStack
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import time

from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client

from channel_stand import FIXTURE, FIXTURE_HASH, ROOT, checked_copy, form, start_proxy, stop, verify_form


def local_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


async def wait_local(process, port):
    for _ in range(160):
        assert process.poll() is None, "1C process exited before opening the embedded port"
        try:
            _, writer = await asyncio.open_connection("127.0.0.1", port)
        except OSError:
            await asyncio.sleep(.4)
        else:
            writer.close()
            await writer.wait_closed()
            return
    raise TimeoutError("Embedded HTTP startup")


async def exercise(endpoint, modern, label):
    async with streamablehttp_client(endpoint) as (reader, writer, _):
        async with ClientSession(reader, writer) as client:
            await client.initialize()

            async def call(tool, **args):
                reply = await client.call_tool(tool, args)
                value = reply.structuredContent
                if value is None:
                    value = json.loads(reply.content[0].text)
                return value.get("result", value)

            query = "ВЫБРАТЬ &Параметр КАК Ответ ОБЪЕДИНИТЬ ВСЕ ВЫБРАТЬ 2 КАК Ответ УПОРЯДОЧИТЬ ПО Ответ"
            results = []
            for limit in (2, 1):
                reply = await call("execute_query", query=query, params={"Параметр": 1},
                                   limit=limit, include_schema=True)
                assert reply["success"] and reply["data"] == [{"Ответ": i + 1} for i in range(limit)], label
                assert reply["truncated"] == (limit == 1) and "Число" in reply["schema"]["columns"][0]["types"]
                results.append((reply["data"], reply["truncated"], reply["schema"]["columns"]))
            error = await call("execute_query", query="ВЫБРАТЬ (")
            assert not error.get("success") and error.get("error")
            print(label, "query: typed params, exact limit, extra row, failure OK", flush=True)

            response = await call("execute_query", query=(
                "ВЫБРАТЬ ПЕРВЫЕ 1 Т.Ссылка КАК Цель ИЗ Справочник.Номенклатура КАК Т УПОРЯДОЧИТЬ ПО Т.Код"))
            assert response["success"], "Missing demo catalog"
            if response["data"]:
                target = response["data"][0]["Цель"]
            else:
                print(label, "empty catalog, synthetic UUID", flush=True)
                target = {"_objectRef": True, "ТипОбъекта": "СправочникСсылка.Номенклатура",
                          "УникальныйИдентификатор": "de000089-0000-4000-b000-000000000001"}
            args = dict(target_object_description=target, search_scope=["documents", "accumulation_registers"])
            for mode, extra in (("normal", {}), ("bounded", {"limit_hits": 1}),
                                ("unmatched", {"meta_filter": {"names": ["Документ.ТестОтсутствует"]}})):
                elapsed = []
                for _ in range(4 if mode == "normal" else 1):
                    started = time.perf_counter()
                    result = await call("find_references_to_object", **args, **extra)
                    elapsed.append(round((time.perf_counter() - started) * 1000, 1))
                    assert result["success"], (label, mode, str(result.get("error"))[:160])
                data = result["data"]
                assert data["total_hits"] == len(data["hits"]) <= extra.get("limit_hits", 200)
                summary = {key: data.get(key) for key in ("total_hits", "candidates_checked",
                    "candidates_succeeded", "candidates_denied", "candidates_failed", "candidates_not_checked",
                    "truncated", "warnings")}
                summary["coverage"] = data.get("coverage", "unknown")
                print(label, mode, elapsed, "ms", summary, flush=True)
                if not modern:
                    assert summary["coverage"] == "unknown" and "truncated" not in data
                    continue
                assert data["scope"]["session"] and data["observed_at"]
                assert data["candidates_checked"] == (
                    data["candidates_succeeded"] + data["candidates_failed"] + data["candidates_denied"])
                assert data["candidates_succeeded"] == sum(
                    row["status"] in ("found", "empty") for row in data["sections"])
                if mode == "normal":
                    assert data["coverage"] == "complete" and data["truncated"] is False
                if mode == "bounded" and data["candidates_not_checked"]:
                    assert data["coverage"] == "partial"
                if mode == "unmatched":
                    assert data["coverage"] == "partial" and data["skipped_names"]
            return results


async def run(proxy, previous, current):
    work = Path(tempfile.mkdtemp(dir=ROOT / ".local", prefix="channel-stand-"))
    print(work.name, flush=True)
    for key in ("qa1", "qa2"):
        (work / key).mkdir()
        checked_copy(FIXTURE, work / key / "1Cv8.1CD", FIXTURE_HASH)
    subprocess.run(["pwsh", "-NoProfile", "-File", Path(__file__).with_name("channel_preflight.ps1"),
                    "-Stand", work], check=True)
    os.environ["LOCALAPPDATA"] = str(work)
    port = local_port()
    config = work / "config.json"
    config.write_text(json.dumps(dict(port=port, channels=[], auto_register=True)))
    http = f"http://127.0.0.1:{port}"
    baseline = None
    with ExitStack() as stack:
        server = start_proxy(work, config, proxy, False)
        stack.callback(stop, server)
        await asyncio.sleep(2)
        assert server.poll() is None
        for key, epf in (("qa1", previous), ("qa2", current)):
            with form(work, epf, key, key, http) as client:
                await verify_form(client, http + "/mcp", key, "http")
                result = await exercise(http + "/mcp?channel=" + key, key == "qa2", key + "/proxy")
                if baseline is None:
                    baseline = result
                assert result == baseline
            embedded = local_port()
            with form(work, epf, key, key, None, embedded_port=embedded) as client:
                await wait_local(client, embedded)
                result = await exercise(f"http://127.0.0.1:{embedded}/mcp", key == "qa2", key + "/embedded")
                assert result == baseline


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("proxy", "previous", "current"):
        parser.add_argument(name, type=Path)
    args = parser.parse_args()
    asyncio.run(asyncio.wait_for(run(args.proxy.resolve(), args.previous.resolve(), args.current.resolve()), 400))
