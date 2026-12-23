"""Single-use DVC series, one manual reconnect, then read only this stand's window counters."""
import asyncio
from datetime import datetime, timezone
import json
from pathlib import Path
import sqlite3
import sys
import time

from series import series
sys.path.insert(0,str(Path(__file__).resolve().parents[1]/"dvc/terminal"))
from probe import ClientSession, streamablehttp_client, host, port, journal, name, check, channel_token
from pair import call, outcome


def record(step, **fields):
    row = dict(step=step,utc=datetime.now(timezone.utc).isoformat(),**fields)
    with (host/"results.jsonl").open("a",encoding="utf-8") as f:
        print(json.dumps(row),file=f)
    print(step,fields.get("phase",""),fields.get("index",""),fields.get("ms",""),flush=True)


async def wait_state(client, ready):
    end=time.monotonic()+1200
    while time.monotonic()<end:
        s=await call(client,"get_channel_status")
        check(s["transport"]=="rdp_dvc","wrong route")
        if s["can_dispatch"] if ready else s["link"]=="offline":
            return
        await asyncio.sleep(.075 if ready else .4)
    raise TimeoutError("No requested state")


async def monitor(client):
    for i in range(3):
        begin=time.time()
        op=await call(client,"execute_code_operation",code="Результат = ТекущаяУниверсальнаяДатаВМиллисекундах();",
                      execution_context="client",request_id=f"clock68-{i}",wait_timeout_ms=3000)
        end=time.time()
        check(op["status"]=="succeeded","clock operation failed")
        record("clock",begin=begin,end=end,terminal=op["result"]["data"])
        await wait_state(client,True)
    await counters(client)


async def counters(client):
    code=r'''Части68 = СтрРазделить(СтрокаСоединенияИнформационнойБазы(), ";");
Путь68 = СтрЗаменить(Сред(Части68[0], 6), Символ(34), "");
Если СтрНайти(НРег(Путь68), "\toolkitrdp-") = 0 Тогда ВызватьИсключение "stand only"; КонецЕсли;
Снимок68 = ПолучитьИмяВременногоФайла("csv");
КопироватьФайл(Путь68 + "\window68.csv", Снимок68);
Док68 = Новый ТекстовыйДокумент;
Док68.Прочитать(Снимок68, КодировкаТекста.UTF8);
Результат = Док68.ПолучитьТекст();'''
    op=await call(client,"execute_code_operation",code=code,execution_context="client",request_id="window68-copy",wait_timeout_ms=0)
    snap=await outcome(client,op["operation_id"],"window")
    check(snap["status"]=="succeeded",str(snap.get("result"))[:180])
    data=snap["result"]["data"]
    check(data.startswith("utc,cpu,private,handles,read,write,other,visible,ok,ms"),"Unexpected monitor data")
    (host/"window.csv").write_text(data,encoding="ascii")
    print("Window samples",len(data.splitlines())-1,flush=True)


async def run(client,db):
    def generation():
        return db.execute("SELECT generation FROM dvc_binding WHERE name=?",(name,)).fetchone()[0]
    await wait_state(client,True)
    initial=generation()
    record("ready")
    await series(client,record,True)
    await wait_state(client,True)
    record("disconnect_now")
    await wait_state(client,False)
    record("offline")
    await wait_state(client,True)
    record("reconnected")
    for i in range(6):
        start=time.perf_counter()
        out=await call(client,"execute_query",query="ВЫБРАТЬ 42 КАК Ответ",request_id=f"resume68-{i}")
        ms=round(1000*(time.perf_counter()-start),3)
        check(out.get("data")==[{"Ответ":42}],"bad resumed query")
        record("resume",index=i,ms=ms)
    check(generation()!=initial,"old generation")
    counts=db.execute("SELECT count(*),count(digest),count(distinct operation) FROM dvc_delivery").fetchone()
    check(counts==(47,47,47),str(counts))
    record("verified",count=counts[0])
    await wait_state(client,True)
    await monitor(client)


async def main():
    if (host/"results.jsonl").exists():
        raise ValueError("use fresh host")
    db=sqlite3.connect(journal.as_uri()+"?mode=ro",uri=True,isolation_level=None)
    end=time.monotonic()+1500
    while not db.execute("SELECT 1 FROM dvc_binding WHERE name=? AND bound=1",(name,)).fetchone():
        check(time.monotonic()<end,"No binding")
        await asyncio.sleep(.1)
    record("bound")
    token=channel_token(db,name)
    async with streamablehttp_client(f"http://127.0.0.1:{port}/mcp?channel={name}",headers={"Authorization":"Bearer "+token}) as (r,w,_):
        async with ClientSession(r,w) as c:
            await c.initialize()
            await run(c,db)


if __name__=="__main__":
    asyncio.run(main())
