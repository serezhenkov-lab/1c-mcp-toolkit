"""Проверка запросов и клиентского/серверного BSL через работающий Toolkit."""

import argparse
import asyncio
import json
from datetime import timedelta

from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client


async def check(url, check_diagnostics):
    async with streamablehttp_client(url) as (reader, writer, _):
        async with ClientSession(reader, writer, read_timeout_seconds=timedelta(seconds=45)) as client:
            await client.initialize()
            tools = {item.name for item in (await client.list_tools()).tools}
            assert {"execute_code", "execute_query", "set_approval_mode", "get_screenshot"} <= tools
            assert "submit_for_deanonymization" not in tools
            assert not any(name.startswith("test_") for name in tools)

            async def call(tool, **params):
                reply = await client.call_tool(tool, params)
                body = reply.structuredContent
                if body is None:
                    body = json.loads(reply.content[0].text)
                return body.get("result", body)

            async def query():
                reply = await call("execute_query", query="ВЫБРАТЬ &Число КАК Значение",
                                   params={"Число": 42}, include_schema=True)
                assert reply["success"] and reply["data"] == [{"Значение": 42}], reply
                assert "Число" in reply["schema"]["columns"][0]["types"], reply
                return reply

            async def code(text, context):
                reply = await call("execute_code", code=text, execution_context=context)
                assert reply["success"], reply
                return reply["data"]

            literal = "[EMAIL-00001]"
            raw = await call("execute_query", query="ВЫБРАТЬ &Текст КАК Email", params={"Текст": literal})
            assert raw["success"] and raw["data"] == [{"Email": literal}], raw
            assert "schema" not in raw or raw["schema"] is None, raw
            for context in ("client", "server"):
                assert await code("Результат = 6 * 7;", context) == 42
                assert await code('Результат = "[EMAIL-00001]";', context) == literal
            failure = await call("execute_query", query="ВЫБРАТЬ (")
            assert not failure["success"] and failure["error"], failure
            await query()

            if check_diagnostics:
                # Меняем только реквизит открытой формы. Настройки пользователя не записываем.
                previous = await code("Результат = РасширеннаяДиагностика;", "client")
                assert isinstance(previous, bool)

                async def set_diagnostics(value):
                    literal = "Истина" if value else "Ложь"
                    actual = await code(f"РасширеннаяДиагностика = {literal}; "
                                        "Результат = РасширеннаяДиагностика;", "client")
                    assert actual is value

                try:
                    for enabled in (False, True):
                        await set_diagnostics(enabled)
                        reply = await query()
                        assert ("execution_ms" in reply.get("diagnostics", {})) == enabled, reply
                finally:
                    await set_diagnostics(previous)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("url", help="URL /mcp, для прокси можно указать ?channel=...")
    parser.add_argument("--check-diagnostics", action="store_true",
                        help="Проверить оба режима расширенного ответа в выделенном сеансе")
    args = parser.parse_args()
    asyncio.run(check(args.url, args.check_diagnostics))
    print("Проверки Toolkit пройдены.")
