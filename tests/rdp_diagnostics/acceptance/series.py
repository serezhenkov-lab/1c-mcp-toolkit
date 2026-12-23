import asyncio
import json
from datetime import datetime, timezone
from time import perf_counter


async def series(client, record, dvc=False, check_admission=False):
    for phase, count in (("warmup",1),("burst",20),("pause",20)):
        if phase=="burst":
            await asyncio.sleep(10)
            record("idle_start")
            await asyncio.sleep(20)
            record("idle_end")
        for i in range(count):
            if phase=="pause":
                await asyncio.sleep(4)
            args={"query":"ВЫБРАТЬ 42 КАК Ответ"}
            if dvc:
                args["request_id"]=f"bench68-{phase}-{i}"
            utc=datetime.now(timezone.utc).isoformat()
            start=perf_counter()
            checks=0
            if check_admission and phase!="warmup":
                while True:
                    state=(await client.call_tool("get_channel_status",{})).structuredContent["result"]
                    checks+=1
                    if state.get("admission")=="open":
                        break
                    if checks==1:
                        record("hold",reason=state.get("recovery",{}).get("reason"),mode=state.get("admission"))
                    if perf_counter()-start>15:
                        raise TimeoutError("File channel not available")
                    await asyncio.sleep(.05)
            send=perf_counter()
            reply=await client.call_tool("execute_query",args)
            ms=round(1000*(perf_counter()-start),3)
            out=reply.structuredContent["result"] if not reply.isError else {}
            ok=out.get("data")==[{"Ответ":42}]
            record("sample",phase=phase,index=i,start=utc,ms=ms,ok=ok,error=out.get("error"),
                   checks=checks,admission_ms=round(1000*(send-start),3),
                   bytes_out=len(json.dumps(out,ensure_ascii=False,separators=(",",":")).encode()))
            if not ok:
                raise RuntimeError("Unexpected result, do not replay")
