"""Проверка запросов и клиентского/серверного BSL через работающий Toolkit."""

import argparse
import asyncio
import json
from datetime import timedelta

from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client


async def check_query_limits(call):
    # Синтетическая выборка 0..1099 доступна даже в пустой информационной базе.
    def numbers(count):
        return " ОБЪЕДИНИТЬ ВСЕ ".join(f"ВЫБРАТЬ {n} КАК Цифра" for n in range(count))

    value = "Сотни.Цифра * 100 + Десятки.Цифра * 10 + Единицы.Цифра"
    query = (f"ВЫБРАТЬ {value} КАК Номер ИЗ ({numbers(11)}) КАК Сотни, "
             f"({numbers(10)}) КАК Десятки, ({numbers(10)}) КАК Единицы "
             f"ГДЕ {value} < &Количество УПОРЯДОЧИТЬ ПО Номер")
    for limit in (2, 1000):
        for count in (0, limit, limit + 1):
            for include_schema in (False, True):
                reply = await call("execute_query", query=query, params={"Количество": count},
                                   limit=limit, include_schema=include_schema)
                case = (limit, count, include_schema)
                assert reply["success"], (case, reply.get("error"))
                assert reply.get("truncated") is (count > limit), case
                assert reply["data"] == [{"Номер": n} for n in range(min(count, limit))], case
                assert ("schema" in reply) is include_schema, case
                if include_schema:
                    assert reply["schema"]["columns"][0]["name"] == "Номер", case


async def check_code_messages(call):
    first = await call("execute_code", code='Сообщить("TK-MESSAGES-A"); Результат = 41;')
    assert first["success"] and first["messages"] == ["TK-MESSAGES-A"], first

    second = await call(
        "execute_code", execution_context="server",
        code='М = Новый СообщениеПользователю; М.Текст = "TK-MESSAGES-B"; '
             'М.Сообщить(); М.Сообщить(); Результат = 42;',
    )
    assert second["success"] and second["messages"] == ["TK-MESSAGES-B"] * 2, second

    empty = await call("execute_code", code="Результат = 43;")
    assert empty["success"] and empty["messages"] == [], empty

    failure = await call(
        "execute_code", code='Сообщить("TK-MESSAGES-REJECT"); ВызватьИсключение "TK-MESSAGES-STOP";',
    )
    assert not failure["success"] and "TK-MESSAGES-STOP" in failure["error"], failure
    assert failure["messages"] == ["TK-MESSAGES-REJECT"], failure

    client = await call("execute_code", code='Сообщить("TK-MESSAGES-CLIENT"); Результат = 44;',
                        execution_context="client")
    assert client["success"] and "messages" not in client, client


async def check(url, check_diagnostics, check_messages):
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
            await check_query_limits(call)

            if check_diagnostics or check_messages:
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
                        if check_diagnostics:
                            reply = await query()
                            assert ("execution_ms" in reply.get("diagnostics", {})) == enabled, reply
                        if check_messages:
                            await check_code_messages(call)
                finally:
                    await set_diagnostics(previous)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("url", help="URL /mcp, для прокси можно указать ?channel=...")
    parser.add_argument("--check-diagnostics", action="store_true",
                        help="Проверить оба режима расширенного ответа в выделенном сеансе")
    parser.add_argument("--check-code-messages", action="store_true",
                        help="Проверить сообщения серверного кода через открытую форму")
    args = parser.parse_args()
    asyncio.run(check(args.url, args.check_diagnostics, args.check_code_messages))
    print("Проверки Toolkit пройдены.")
