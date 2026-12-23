"""Q21 on one 1C process, 14 large replies under the normal 64 MiB retention quota."""
import asyncio
import sqlite3
import time
from dvc import (host, name, journal, port, channel_token, record, wait_state, check,
                 call, outcome, ClientSession, streamablehttp_client)


async def snapshot(c):
    code=r'''Части68 = СтрРазделить(СтрокаСоединенияИнформационнойБазы(), ";");
Путь68 = СтрЗаменить(Сред(Части68[0], 6), Символ(34), "");
Если СтрНайти(НРег(Путь68), "\toolkitrdp-") = 0 Тогда ВызватьИсключение "stand only"; КонецЕсли;
Док68 = Новый ТекстовыйДокумент;
Док68.Прочитать(Путь68 + "\memory68.csv", КодировкаТекста.UTF8);
Результат = Док68.ПолучитьТекст();'''
    op=await call(c,"execute_code_operation",code=code,execution_context="client",
                  request_id="mem68-csv",wait_timeout_ms=0)
    snap=await outcome(c,op["operation_id"],"counters")
    check(snap["status"]=="succeeded","CSV read failed")
    data=snap["result"]["data"]
    check(data.startswith("utc,pid,private,working,handles,threads,cpu"),"wrong columns")
    (host/"memory.csv").write_bytes(data.encode("ascii"))
    record("saved",samples=len(data.splitlines())-1)


async def run(c,db):
    def generation():
        return db.execute("select generation from dvc_binding where name=?",(name,)).fetchone()[0]

    async def clock(label):
        await wait_state(c,True)
        start=time.time()
        op=await call(c,"execute_code_operation",code="Результат = ТекущаяУниверсальнаяДатаВМиллисекундах();",
                      execution_context="client",request_id="mem68-time-"+label,wait_timeout_ms=5000)
        check(op["status"]=="succeeded","clock failure")
        record("clock",phase=label,begin=start,end=time.time(),terminal=op["result"]["data"])
        await wait_state(c,True)

    async def short(label):
        out=await call(c,"execute_query",query="ВЫБРАТЬ 42 КАК Ответ",request_id="mem68-short-"+label)
        check(out.get("data")==[{"Ответ":42}],"short response")
        record("control",phase=label)

    async def rest(label,seconds):
        record("rest",phase=label,seconds=seconds)
        await asyncio.sleep(seconds)
        await clock(label)

    async def batch(i):
        record("begin",index=i)
        for j in range(2):
            key=f"mem68-batch-{i}-{j}"
            value="я"*29000
            sql=" ОБЪЕДИНИТЬ ВСЕ ".join(["ВЫБРАТЬ &Текст КАК Ответ"]*72)
            start=time.monotonic()
            out=await call(c,"execute_query",query=sql,params={"Текст":value},request_id=key)
            check(out.get("data")==[{"Ответ":value}]*72,"bad large response "+str(out.get("error")))
            size,=db.execute("select result_bytes from operations where request_key=? and state='succeeded'",(key,)).fetchone()
            check(4176000<=size<=4194304,"result size")
            record("large",phase=str(i),index=j,ms=round(1000*(time.monotonic()-start)),size=size)
            await wait_state(c,True)
        await rest("batch"+str(i),55)

    await clock("start")
    await short("warm")
    await rest("base",45)
    for i in range(4):
        await batch(i)
    for i in range(1,4):
        old=generation()
        record("disconnect_now",index=i)
        await wait_state(c,False)
        record("offline",index=i)
        await wait_state(c,True)
        check(old!=generation(),"unchanged generation")
        record("online",index=i)
        await short(str(i))
        await rest("reconnect"+str(i),45)
        await batch(3+i)
    await rest("final",120)
    count=db.execute("select count(*),count(digest),count(distinct operation) from dvc_delivery").fetchone()
    check(count==(31,31,31),str(count))
    record("verified",count=count[0])
    await snapshot(c)


async def main():
    check(not (host/"results.jsonl").exists(),"fresh host required")
    with sqlite3.connect(journal.as_uri()+"?mode=ro",uri=True,isolation_level=None) as db:
        end=time.monotonic()+1800
        while not db.execute("select 1 from dvc_binding where name=? and bound=1",(name,)).fetchone():
            check(time.monotonic()<end,"no binding")
            await asyncio.sleep(.2)
        token=channel_token(db,name)
        async with streamablehttp_client(f"http://127.0.0.1:{port}/mcp?channel={name}",headers={"Authorization":"Bearer "+token}) as (r,w,_):
            async with ClientSession(r,w) as c:
                await c.initialize()
                await run(c,db)


if __name__=="__main__":
    asyncio.run(main())
