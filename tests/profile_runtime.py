"""Сквозная проверка на локальном DebugMcpPilot. Все действия идут через MCP."""
import argparse
import asyncio
import json
from contextlib import asynccontextmanager
from datetime import timedelta

from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client
from mcp.client.sse import sse_client

CLIENT = "799528fe-9577-4418-bf04-2742a8c54cdb"
SERVER = "6ae4cf9b-2401-438b-9a39-2c72294350b9"
TOOLKIT = "e5f6a7b8-c9d0-1234-ef01-345678901234"


@asynccontextmanager
async def session(url, headers=None, *, sse=False):
    transport = sse_client if sse else streamablehttp_client
    async with transport(url, headers=headers) as streams:
        async with ClientSession(*streams[:2], read_timeout_seconds=timedelta(seconds=45)) as client:
            await client.initialize()
            yield client


async def call(client, tool, **args):
    reply = await client.call_tool(tool, args)
    if reply.isError:
        raise RuntimeError(tool, reply.content)
    body = reply.structuredContent or json.loads(reply.content[0].text)
    return body.get("result", body)


async def check_identity(owner):
    identity = await call(owner, "execute_code", execution_context="server", code=(
            'У = ПользователиИнформационнойБазы.ТекущийПользователь(); '
            'Результат = Метаданные.Имя = "DebugMcpPilot" И У.Имя = "ToolkitTester" '
            'И Не У.ЗащитаОтОпасныхДействий.ПредупреждатьОбОпасныхДействиях;'))
    # Embedded TOON represents scalar values as strings.
    if not identity.get("success") or (identity.get("data") is not True and identity.get("data") != "true"):
        raise RuntimeError("Проверьте имя базы, пользователя и флажок защиты", identity)


async def check(port, channel, server_target="ServerEmulation"):
    url = f"http://127.0.0.1:{port}/mcp?channel={channel}"
    async with session(url) as owner, session(url) as other:
        await check_identity(owner)
        await call(owner, "debug_attach")
        try:
            start = await call(owner, "debug_measure_start", include_server=True)
            mid = start["measurement_id"]
            for op in ("stop", "clear", "results", "start"):
                assert (await other.call_tool("debug_measure_" + op, {})).isError, op
            result = await call(other, "execute_code", execution_context="client",
                                code="Результат = PilotClient.ПроверитьСервер();")
            assert result["data"] == "PILOT-CLIENT:42/TEST-SERVER:2/TEST-SERVER:4/TEST-SERVER:6", result
            profile = await call(owner, "debug_measure_stop", measurement_id=mid)
            assert profile["all_targets_received"] and not profile["partial"], profile.get("warning")
            assert {t["target_type"] for t in profile["targets"]} == {"ManagedClient", server_target}, profile["targets"]

            async def page(**args):
                return await call(owner, "debug_measure_results", measurement_id=mid, **args)

            assert (await page(limit=2, offset=2))["rows"] == profile["rows"][2:4]
            client_rows = (await page(object_id=CLIENT, server_calls_only=True))["rows"]
            server_rows = (await page(object_id=SERVER, target_type=server_target))["rows"]
            assert any(r["line"] == 18 and r["count"] == 3 and r["server_call"] for r in client_rows)
            assert any(r["line"] == 7 and r["count"] == 3 for r in server_rows)
            app = await page(exclude_object_id=TOOLKIT, limit=200)
            assert all(r["module"]["object_id"] != TOOLKIT for r in app["rows"])
            assert (await call(owner, "debug_measure_stop", measurement_id=mid))["rows"] == profile["rows"]
            await call(owner, "debug_measure_clear", measurement_id=mid)
            assert (await owner.call_tool("debug_measure_results", {})).isError
            await call(owner, "debug_set_breakpoint", object_id=CLIENT, line=18)
            run = asyncio.create_task(call(other, "execute_code", execution_context="client",
                                           code="Результат = PilotClient.ПроверитьСервер();"))
            try:
                hit = await call(owner, "debug_wait_for_stop")
                assert hit["configured_breakpoint"]
                stack = await call(owner, "debug_get_call_stack")
                assert stack["frames"][0]["line"] == 18
            finally:
                await owner.call_tool("debug_clear_breakpoint", {})
                await owner.call_tool("debug_continue", {})
                resumed = await run
            assert resumed["success"]
            print(json.dumps({"measurement_id": mid, "rows": profile["total_rows"], "application": app["total_rows"],
                              "targets": profile["targets"], "client": client_rows, "server": server_rows}))
        finally:
            await call(owner, "debug_detach")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--port", type=int, required=True)
    parser.add_argument("--channel", required=True)
    parser.add_argument("--server-target", choices=["ServerEmulation", "Server"], default="ServerEmulation")
    args = parser.parse_args()
    asyncio.run(check(args.port, args.channel, args.server_target))
