"""Интеграционный тест журнала на DebugMcpPilot с функциями ПроверитьСервер и ПроверитьПакетом."""
import argparse
import asyncio
import secrets

from profile_runtime import CLIENT, SERVER, call, check_identity, session


async def check(url, server_target="ServerEmulation"):
    # The recovery credential stays in memory and is never a tool argument.
    headers = {"X-Toolkit-Profile-Key": secrets.token_hex(32)}
    scenario = "Pilot 3"
    async with session(url) as reader:
        await check_identity(reader)

        async def trigger(name):
            reply = await call(reader, "execute_code", execution_context="client",
                               code=f"Результат = PilotClient.{name}();")
            assert reply["data"] == "PILOT-CLIENT:42/TEST-SERVER:2/TEST-SERVER:4/TEST-SERVER:6"

        async def start(owner, timeout=90):
            data = await call(owner, "debug_measure_start", scenario=scenario,
                              include_server=True, timeout_seconds=timeout)
            return data["measurement_id"]

        async with session(url, headers) as owner:
            await call(owner, "debug_attach")
            before = await start(owner)
        assert (await reader.call_tool("debug_measure_recover", {"measurement_id": before})).isError
        async with session(url, headers) as owner:
            await call(owner, "debug_measure_recover", measurement_id=before)
            try:
                await call(owner, "debug_measure_extend", measurement_id=before, timeout_seconds=15)
                await trigger("ПроверитьСервер")
                await call(owner, "debug_measure_stop", measurement_id=before)
                await call(owner, "debug_measure_clear")
                await call(reader, "debug_measure_pin", measurement_id=before, pinned=True)
                after = await start(owner)
                await trigger("ПроверитьПакетом")
                await call(owner, "debug_measure_stop", measurement_id=after)
                await call(owner, "debug_measure_clear")
                diff = await call(reader, "debug_measure_compare", before_id=before, after_id=after)
                assert diff["matched"] > 0 and not diff["partial"]
                assert diff["before"]["pinned"]
                for mid, line, count in [(before, 18, 3), (after, 25, 1)]:
                    page = await call(reader, "debug_measure_results", measurement_id=mid,
                                      object_id=CLIENT, server_calls_only=True)
                    assert {t["target_type"] for t in page["targets"]} == {"ManagedClient", server_target}
                    assert all(t["packets"] > 0 for t in page["targets"])
                    assert [(r["target_type"], r["line"], r["count"]) for r in page["rows"]] == [
                        ("ManagedClient", line, count)]
                    page = await call(reader, "debug_measure_results", measurement_id=mid,
                                      object_id=SERVER, target_type=server_target)
                    assert any(r["line"] == 7 and r["count"] == 3 for r in page["rows"])
                    print(mid, server_target, "строка вызова", line, "выполнений", count)
                print("Сценарии совпали, клиентские обращения 3 и 1, серверные расчёты 3 и 3.")
            finally:
                await call(reader, "debug_measure_pin", measurement_id=before, pinned=False)
                await call(owner, "debug_detach")
            await call(owner, "debug_attach")
            timed = await start(owner, timeout=5)
            await trigger("ПроверитьСервер")
        for _ in range(30):
            await asyncio.sleep(1)
            items = (await call(reader, "debug_measure_list"))["items"]
            saved = next((r for r in items if r["measurement_id"] == timed), None)
            if saved:
                break
        assert saved and saved["reason"] == "timeout" and not saved["partial"], saved
        assert (await call(reader, "debug_status"))["available"]
        await call(reader, "debug_measure_delete", measurement_id=timed)
        assert (await reader.call_tool("debug_measure_results", {"measurement_id": timed})).isError
        print("Восстановление, изоляция, продление, таймаут, закрепление и удаление проверены.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--port", type=int, required=True)
    parser.add_argument("--channel", required=True)
    parser.add_argument("--server-target", choices=["ServerEmulation", "Server"], default="ServerEmulation")
    args = parser.parse_args()
    asyncio.run(check(f"http://127.0.0.1:{args.port}/mcp?channel={args.channel}", args.server_target))
