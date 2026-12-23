"""Run one recovery case per fresh -Recovery stand. Only verify after a proxy restart."""
import argparse
import asyncio
import sqlite3
import time

from pair import call, ready
from probe import ClientSession, streamablehttp_client, host, port, journal, name, check, channel_token

values = dict(timeout=671, proxy=672, saved=673, crash=674)


async def test(client, db, mode, verify):
    key = name + "-" + mode
    code = fr'''Части67 = СтрРазделить(СтрокаСоединенияИнформационнойБазы(), ";");
Путь67 = СтрЗаменить(Сред(Части67[0], 6), Символ(34), "");
Если СтрНайти(НРег(Путь67), "toolkitrdp-") = 0 Тогда ВызватьИсключение "stand only"; КонецЕсли;
Лог67 = Новый ЗаписьТекста(Путь67 + "\r67-{mode}-" + Строка(Новый УникальныйИдентификатор) + ".flag", КодировкаТекста.UTF8);
Лог67.ЗаписатьСтроку("1");
Лог67.Закрыть();
До67 = ТекущаяУниверсальнаяДатаВМиллисекундах() + 3000;
Пока ТекущаяУниверсальнаяДатаВМиллисекундах() < До67 Цикл КонецЦикла;
Результат = {values[mode]};'''
    args = dict(request_id=key, code=code, execution_context="client", wait_timeout_ms=50)
    row = db.execute("SELECT id FROM operations WHERE channel=? AND request_key=?", (name, key)).fetchone()
    if verify:
        check(row, "Original operation missing")
        op = row[0]
        if mode in ("proxy", "saved"):
            check((host / (mode + ".running")).read_text() == op, "Operation changed on restart")
    else:
        check(not row, "Already submitted, use --verify")
        await ready(client)
        start = time.monotonic()
        first = await call(client, "execute_code_operation", **args)
        print(mode, "wait returned", first.get("status"), round((time.monotonic()-start)*1000), "ms")
        check(first.get("status") in ("queued", "awaiting_approval", "running"), str(first)[:240])
        op = first["operation_id"]
    last = None
    end = time.monotonic() + 180
    while True:
        snap = await call(client, "get_operation", operation_id=op)
        status = snap.get("status")
        if status != last:
            print(mode, status, flush=True)
            last = status
        if status == "running" and mode in ("proxy", "saved") and not verify:
            (host / (mode + ".running")).write_text(op)
            return
        if status not in ("queued", "running", "awaiting_approval", "unknown"):
            break
        if status == "unknown" and mode == "crash":
            await asyncio.sleep(23)
            snap = await call(client, "get_operation", operation_id=op)
            state = await call(client, "get_channel_status")
            print("after crash", state.get("reason"), state.get("can_dispatch"))
            check(state.get("reason") == "reconciliation_required", "Unexpected block reason")
            check(state["can_dispatch"] is False, "Unblocked")
            break
        check(time.monotonic() < end, "Inspect original operation")
        await asyncio.sleep(.15)
    expected = "unknown" if mode == "crash" else "succeeded"
    check(snap.get("status") == expected, str(snap.get("result") or snap)[:300])
    if expected == "succeeded":
        check(snap["result"]["data"] == values[mode], "Unexpected result")
        await ready(client)
    prior = await call(client, "get_operation_by_request_id", request_id=key)
    again = await call(client, "execute_code_operation", **args)
    for result in (prior, again):
        check(result.get("operation_id") == op and result.get("status") == expected, str(result)[:240])
    counts = db.execute("""SELECT count(*),count(digest) FROM operations JOIN dvc_delivery ON id=operation
        WHERE channel=? AND request_key=?""", (name, key)).fetchone()
    check(counts == (1, int(expected == "succeeded")), str(counts))
    print(mode, expected, "same operation, delivery/digest", counts)


async def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=values)
    parser.add_argument("--verify", action="store_true")
    args = parser.parse_args()
    db = sqlite3.connect(journal.as_uri()+"?mode=ro", uri=True, isolation_level=None)
    token = channel_token(db, name)
    url = f"http://127.0.0.1:{port}/mcp?channel={name}"
    async with streamablehttp_client(url, headers={"Authorization": "Bearer " + token}) as (r, w, _):
        async with ClientSession(r, w) as client:
            await client.initialize()
            await test(client, db, args.mode, args.verify)


if __name__ == "__main__":
    asyncio.run(main())
