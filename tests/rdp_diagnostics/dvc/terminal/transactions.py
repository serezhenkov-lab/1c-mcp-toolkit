"""Submit once per disposable file database. The terminal checks the committed rows."""
import argparse
import asyncio
import sqlite3

from pair import call, outcome, ready
from probe import ClientSession, streamablehttp_client, host, port, journal, name, check, channel_token


def transaction(role):
    commit = "ЗафиксироватьТранзакцию();" if role == "b" else ""
    return fr'''Части67 = СтрРазделить(СтрокаСоединенияИнформационнойБазы(), ";");
Путь67 = СтрЗаменить(Сред(Части67[0], 6), Символ(34), "");
Если Прав(Путь67, 1) = "\" Тогда Путь67 = Лев(Путь67, СтрДлина(Путь67) - 1); КонецЕсли;
Если НРег(Лев(Прав(Путь67, 44), 13)) <> "\toolkitrdp-{role}" Тогда ВызватьИсключение "stand only"; КонецЕсли;
Если ПользователиИнформационнойБазы.ТекущийПользователь().Имя <> "MVPTester" Тогда ВызватьИсключение "stand user"; КонецЕсли;
Лог67 = Новый ЗаписьТекста(Путь67 + "\entry67-" + Строка(Новый УникальныйИдентификатор) + ".flag", КодировкаТекста.UTF8);
Лог67.Закрыть();
НачатьТранзакцию();
Попытка
    Элемент67 = Справочники.Номенклатура.СоздатьЭлемент();
    Элемент67.Наименование = "R67-" + Прав(Путь67, 32);
    Элемент67.Записать();
    {commit}
    Лог67 = Новый ЗаписьТекста(Путь67 + "\cut67.flag", КодировкаТекста.UTF8);
    Лог67.Закрыть();
    До67 = ТекущаяУниверсальнаяДатаВМиллисекундах() + 5000;
    Пока ТекущаяУниверсальнаяДатаВМиллисекундах() < До67 Цикл КонецЦикла;
Исключение
    Если ТранзакцияАктивна() Тогда ОтменитьТранзакцию(); КонецЕсли;
    ВызватьИсключение;
КонецПопытки;
Если ТранзакцияАктивна() Тогда ОтменитьТранзакцию(); КонецЕсли;
Результат = "missed cut";'''


async def run(client, db, channel, role):
    key = channel + "-write"
    check(not db.execute("SELECT id FROM operations WHERE channel=?", (channel,)).fetchone(),
          "Use a fresh stand for writes")
    await ready(client)
    args = dict(request_id=key, execution_context="server", code=transaction(role), wait_timeout_ms=0)
    first = await call(client, "execute_code_operation", **args)
    op = first["operation_id"]
    snap = await outcome(client, op, role)
    check(snap["status"] == "unknown", str(snap.get("result"))[:400])
    state = await call(client, "get_channel_status")
    check(not state["can_dispatch"] and state["reason"] == "reconciliation_required", str(state)[:140])
    for result in (await call(client, "get_operation_by_request_id", request_id=key),
                   await call(client, "execute_code_operation", **args)):
        check(result.get("operation_id") == op and result.get("status") == "unknown", "Unexpected replay")
    rows = db.execute("""SELECT count(*),count(digest) FROM dvc_delivery
                         JOIN operations ON operation=id WHERE channel=?""", (channel,)).fetchone()
    check(rows == (1, 0), str(rows))
    print(role, "unknown, same ID, dispatch blocked, one delivery without result")


async def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("role", choices=["a", "b"], help="a before commit, b after commit")
    role = parser.parse_args().role
    db = sqlite3.connect(journal.as_uri()+"?mode=ro", uri=True, isolation_level=None)
    channel = name + "-" + role
    token = channel_token(db, channel)
    url = f"http://127.0.0.1:{port}/mcp?channel={channel}"
    async with streamablehttp_client(url, headers={"Authorization": "Bearer " + token}) as (r, w, _):
        async with ClientSession(r, w) as client:
            await client.initialize()
            await run(client, db, channel, role)


if __name__ == "__main__":
    asyncio.run(main())
