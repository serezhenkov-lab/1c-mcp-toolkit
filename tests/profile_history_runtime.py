"""Интеграционный тест журнала на DebugMcpPilot с функциями ПроверитьСервер и ПроверитьПакетом."""
import argparse
import asyncio
import secrets

from functools import partial

from profile_runtime import CLIENT, SERVER, call, check_identity, session as open_session


async def check_breakpoint(url, owner, other, trigger, session=open_session):
    await call(owner, "debug_set_breakpoint", object_id=CLIENT, line=18)
    async with session(url) as runner:
        task = asyncio.create_task(trigger("ПроверитьСервер", runner))
        try:
            hit = await call(owner, "debug_wait_for_stop")
            assert hit["configured_breakpoint"]
            frames = (await call(owner, "debug_get_call_stack"))["frames"]
            assert frames[0]["line"] == 18 and not task.done()
            for tool in ("debug_get_call_stack", "debug_continue"):
                assert (await other.call_tool(tool, {})).isError, tool
            assert not task.done()
        finally:
            await owner.call_tool("debug_clear_breakpoint", {})
            await owner.call_tool("debug_continue", {})
            await task
    print("PilotClient:18 — стек и продолжение доступны только владельцу.")


async def check(url, server_target="ServerEmulation", *, embedded=False, breakpoint=False, sse=False, http_poll=False):
    session = partial(open_session, sse=sse)
    private_history = embedded or http_poll
    # The recovery credential stays in memory and is never a tool argument.
    headers = {"X-Toolkit-Profile-Key": secrets.token_hex(32)}
    scenario = "Pilot 3"
    async with session(url) as reader, session(url, headers if private_history else None) as history:
        await check_identity(reader)

        async def trigger(name, client=reader):
            reply = await call(client, "execute_code", execution_context="client",
                               code=f"Результат = PilotClient.{name}();")
            assert reply["success"] and reply["data"].strip('"') == "PILOT-CLIENT:42/TEST-SERVER:2/TEST-SERVER:4/TEST-SERVER:6"

        async def start(owner, timeout=90):
            data = await call(owner, "debug_measure_start", scenario=scenario,
                              include_server=True, timeout_seconds=timeout)
            assert data["recoverable"]
            return data["measurement_id"]

        async with session(url, headers) as owner:
            await call(owner, "debug_attach")
            try:
                if breakpoint:
                    await check_breakpoint(url, owner, reader, trigger, session)
                before = await start(owner)
            except BaseException:
                await owner.call_tool("debug_detach", {})
                raise
        assert (await reader.call_tool("debug_measure_recover", {"measurement_id": before})).isError
        async with session(url, headers) as owner:
            await call(owner, "debug_measure_recover", measurement_id=before)
            try:
                await call(owner, "debug_measure_extend", measurement_id=before, timeout_seconds=15)
                await trigger("ПроверитьСервер")
                await call(owner, "debug_measure_stop", measurement_id=before)
                await call(owner, "debug_measure_clear")
                if private_history:
                    assert (await reader.call_tool("debug_measure_results", {"measurement_id": before})).isError
                    assert (await call(reader, "debug_measure_list"))["items"] == []
                await call(history, "debug_measure_pin", measurement_id=before, pinned=True)
                after = await start(owner)
                await trigger("ПроверитьПакетом")
                await call(owner, "debug_measure_stop", measurement_id=after)
                await call(owner, "debug_measure_clear")
                diff = await call(history, "debug_measure_compare", before_id=before, after_id=after)
                assert diff["matched"] > 0 and not diff["partial"]
                assert diff["before"]["pinned"]
                for mid, line, count in [(before, 18, 3), (after, 25, 1)]:
                    page = await call(history, "debug_measure_results", measurement_id=mid,
                                      object_id=CLIENT, server_calls_only=True)
                    assert {t["target_type"] for t in page["targets"]} == {"ManagedClient", server_target}
                    assert all(t["packets"] > 0 for t in page["targets"])
                    assert [(r["target_type"], r["line"], r["count"]) for r in page["rows"]] == [
                        ("ManagedClient", line, count)]
                    page = await call(history, "debug_measure_results", measurement_id=mid,
                                      object_id=SERVER, target_type=server_target)
                    assert any(r["line"] == 7 and r["count"] == 3 for r in page["rows"])
                    print(mid, server_target, "строка вызова", line, "выполнений", count)
                print("Сценарии совпали, клиентские обращения 3 и 1, серверные расчёты 3 и 3.")
            finally:
                try:
                    await call(history, "debug_measure_pin", measurement_id=before, pinned=False)
                finally:
                    await call(owner, "debug_detach")
            await call(owner, "debug_attach")
            timed = await start(owner, timeout=5)
            await trigger("ПроверитьСервер")
        for _ in range(30):
            await asyncio.sleep(1)
            items = (await call(history, "debug_measure_list"))["items"]
            saved = next((r for r in items if r["measurement_id"] == timed), None)
            if saved:
                break
        assert saved and saved["reason"] == "timeout" and not saved["partial"], saved
        assert (await call(reader, "debug_status"))["available"]
        await call(history, "debug_measure_delete", measurement_id=timed)
        assert (await history.call_tool("debug_measure_results", {"measurement_id": timed})).isError
        print("Восстановление, изоляция, продление, таймаут, закрепление и удаление проверены.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--port", type=int, required=True)
    route = parser.add_mutually_exclusive_group(required=True)
    route.add_argument("--channel")
    route.add_argument("--embedded", action="store_true")
    parser.add_argument("--http-poll", action="store_true", help="Check private profiles on the registered HTTP channel")
    parser.add_argument("--sse", action="store_true", help="Use legacy SSE for all sessions")
    parser.add_argument("--breakpoint", action="store_true", help="Check PilotClient line 18 before profiling")
    parser.add_argument("--server-target", choices=["ServerEmulation", "Server"], default="ServerEmulation")
    args = parser.parse_args()
    if args.http_poll and not args.channel:
        parser.error("--http-poll requires --channel")
    url = f"http://127.0.0.1:{args.port}/mcp"
    if args.channel:
        url += f"?channel={args.channel}"
    asyncio.run(check(url, args.server_target, embedded=args.embedded, http_poll=args.http_poll,
                      breakpoint=args.breakpoint, sse=args.sse))
