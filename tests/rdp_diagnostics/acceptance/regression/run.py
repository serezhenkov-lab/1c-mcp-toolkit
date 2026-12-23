"""Disposable Q21 HTTP and file stand. Run from repository root with --local or --rdp."""
import asyncio
import base64
import hashlib
import json
import os
from pathlib import Path
import shutil
import socket
import sqlite3
import subprocess
import sys
import time
import uuid
from contextlib import closing
from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client

here = Path(__file__).resolve().parent
local = here.parents[3] / ".local"
run_id = uuid.uuid4().hex
root = local / ("reg68-" + run_id[:8])
exchange = root / "exchange"
journal = root / "journal/operations.sqlite3"
channel = "files68"


def require(condition, reason):
    if not condition:
        raise RuntimeError(reason)


def read(path):
    return json.loads(path.read_text(encoding="utf-8-sig"))


def pack(on_pc):
    root.mkdir()
    kit = local / "rdp068"
    base = local / "rdp066"
    files = read(base / "manifest.json")["files"]
    hashes = {}
    for output, src in {
        "1Cv8.1CD": base/"1Cv8.1CD", "StandUserCheck.epf": base/"StandUserCheck.epf",
        "Toolkit.epf": kit/"kit-Q21/Terminal/MCPToolkit__26_D22_Q21.epf",
        "Legacy.epf": kit/"kit-Q06/Terminal/MCPToolkit__26_D22_Q06.epf",
        "proxy.exe": kit/"kit-Q21/PC/toolkit-proxy.exe", "old.exe": kit/"kit-Q06/PC/toolkit-proxy.exe",
    }.items():
        data = src.read_bytes()
        digest = hashlib.sha256(data).hexdigest()
        if src.parent == base:
            require(digest == files[output], output)
        else:
            require(f"'{src.name}'='{digest}'" in (src.parent/"Setup.ps1").read_text(encoding="utf-8-sig"), output)
        (root/output).write_bytes(data)
        hashes[output] = digest
    ps = (here.parents[1]/"client.ps1").read_text(encoding="utf-8-sig").split("function Start-StandForm")[0]
    ps = ps.replace("'Legacy.epf','StandUserCheck.epf'", "'Legacy.epf','StandUserCheck.epf','proxy.exe'")
    require("'proxy.exe'" in ps, "template drift")
    (root/"client.ps1").write_text(ps+(here/"client-tail.ps1").read_text(encoding="utf-8"),encoding="utf-8-sig")
    (root/"manifest.json").write_text(json.dumps(dict(files=hashes)))
    (root/"start.json").write_text(json.dumps(dict(id=run_id, local=on_pc)))


def log(*args):
    print(*args,flush=True)
    with (root/"report.txt").open("a",encoding="utf-8") as f:
        print(*args,file=f)


def rows():
    with closing(sqlite3.connect(journal.as_uri()+"?mode=ro",uri=True)) as db:
        return db.execute("select id,state,cleaned,ack_reaped from file_dispatch order by rowid").fetchall()


def done(n):
    r = rows()
    return len(r)==n and all(row[1:]==("finished",1,1) for row in r)


def settled():
    # Offline gate for this single-channel test only.
    with closing(sqlite3.connect(journal.as_uri()+"?mode=ro",uri=True)) as db:
        require(db.execute("pragma integrity_check").fetchall()==[("ok",)],"damaged journal")
        return not any(db.execute(sql).fetchone() for sql in (
            "select 1 from file_dispatch where state!='finished' or cleaned!=1 or ack_reaped!=1 or receipt=''",
            "select 1 from file_channel where target!=''",
            "select 1 from operations where state not in ('succeeded','failed','rejected','result_expired')"))


async def wait(test,label,seconds=120):
    end=time.monotonic()+seconds
    while not test():
        require(time.monotonic()<end,label)
        require(not (root/"end.json").exists(), "Client exited at "+label)
        await asyncio.sleep(.2)


async def run(on_pc,burst=False):
    pack(on_pc)
    log(root.name)
    client=proxy=None
    with socket.socket() as sock:
        sock.bind(("127.0.0.1",0))
        port=sock.getsockname()[1]
    config=root/"config.json"
    initial=json.dumps(dict(port=port,channels=[channel],auto_register=False,rdp_dvc=False,
                            monitor={"enabled":False},mcp_discovery_channels=[channel]))
    config.write_text(initial)

    def start(exe):
        with (root/"proxy.log").open("ab") as out:
            return subprocess.Popen([root/exe,"-config",config,"-exchange",exchange,"-journal-copy",journal],
                cwd=root,creationflags=subprocess.CREATE_NO_WINDOW,stderr=out,stdout=out)

    async def call(tool, **args):
        async with streamablehttp_client(f"http://127.0.0.1:{port}/mcp?channel={channel}") as (r,w,_):
            async with ClientSession(r,w) as c:
                await c.initialize()
                reply=await c.call_tool(tool,args)
                require(not reply.isError,tool)
                return reply.structuredContent["result"]

    async def ready(build):
        end=time.monotonic()+120
        while time.monotonic()<end:
            s=await call("get_channel_status")
            fresh=[f for f in s["instances"] if f["fresh"]]
            if any(f["epf_version"].endswith(build) for f in fresh) and s["admission"]=="open":
                log("visible",build,len(fresh),s["admission"])
                return s
            await asyncio.sleep(1)
        raise TimeoutError("no form "+build)

    async def query(n):
        reply=await call("execute_query",query=f"ВЫБРАТЬ {n} КАК Ответ")
        require(reply.get("data")==[{"Ответ":n}],f"query {n} {reply.get('error')}")
        log("query",n)

    try:
        if on_pc:
            env={k:v for k,v in os.environ.items() if k.upper()!="PSMODULEPATH"}
            client=subprocess.Popen(["powershell.exe","-NoProfile","-File",root/"client.ps1","-LocalTest"],cwd=root,env=env)
        def http_ready():
            require(not client or client.poll() is None,"local launcher failed")
            return (root/"http.json").exists()
        await wait(http_ready,"HTTP",360 if on_pc else 2400)
        h=read(root/"http.json")
        require(h["id"]==run_id and h["userChecked"] and h["remote"]!=on_pc and h["count"]==2,"preflight")
        log("HTTP",h["version"],2)
        proxy=start("proxy.exe")
        await wait(lambda:(exchange/channel/"presence/probe.json").exists(),"startup")
        pointer=exchange/channel/"current.json"
        await wait(pointer.exists,"pointer")
        pointer.rename(root/"saved-current")
        try:
            for _ in range(40):
                status=await call("get_channel_status")
                if status.get("admission")=="blocked":
                    break
                await asyncio.sleep(.5)
            require(status.get("admission")=="blocked","missing file not blocked")
            failure=await call("execute_query",query="ВЫБРАТЬ 70 КАК Ответ")
            require(failure.get("error")=="file_channel_blocked" and not rows(),"unsafe dispatch")
            log("DVC off, pointer absent",failure["error"],status["recovery"]["reason"])
        finally:
            (root/"saved-current").rename(pointer)
        (root/"start-Q21").touch()
        s=await ready("Q21")
        sid=s["session"]
        require(not rows(),"unexpected dispatch")
        await asyncio.gather(query(71),query(72))
        await wait(lambda:done(2),"concurrent receipts")
        log("concurrent OK")
        # Stop the host once the request exists. Never resend it.
        task=asyncio.create_task(query(73))
        folder=exchange/channel/sid
        await wait(lambda:any(folder.glob("*.request.json")),"published",30)
        proxy.terminate()
        proxy.wait(10)
        await asyncio.gather(task,return_exceptions=True)
        before=rows()
        require(len(before)==3 and before[-1][1]!="finished" and not settled(),"rollback should be blocked")
        log("rollback blocked",before[-1][1])
        response=folder/(before[-1][0]+".response.json")
        await wait(response.exists,"offline response")
        raw=response.read_bytes()
        body=json.loads(raw.decode("utf-8-sig"))
        require(body["id"]==before[-1][0] and body["success"] and
                body.get("data")==[{"Ответ":73}],"late result identity "+str(list(body)))
        log("late response")
        proxy=start("proxy.exe")
        await wait(lambda:done(3),"recovery")
        require([r[0] for r in rows()]==[r[0] for r in before],"unexpected replay")
        with closing(sqlite3.connect(journal.as_uri()+"?mode=ro",uri=True)) as db:
            require(db.execute("select receipt from file_dispatch where id=?",(before[-1][0],)).fetchone()==
                    ("v1:"+base64.b64encode(hashlib.sha256(raw).digest()).decode(),),"wrong late receipt")
        log("recovered same IDs")
        total=3
        if burst:
            # One MCP session, no admission check and no delay or replay between calls.
            async with streamablehttp_client(f"http://127.0.0.1:{port}/mcp?channel={channel}") as (r,w,_):
                async with ClientSession(r,w) as c:
                    await c.initialize()
                    for n in range(80,104):
                        out=await c.call_tool("execute_query",{"query":f"ВЫБРАТЬ {n} КАК Ответ"})
                        require(not out.isError,"burst SDK error")
                        value=out.structuredContent["result"]
                        if value.get("error"):
                            status=await call("get_channel_status")
                            log("burst refusal",n,value["error"],status["admission"],status["recovery"]["reason"])
                            require(value["error"]=="file_channel_blocked","unexpected refusal")
                            continue
                        require(value.get("data")==[{"Ответ":n}], "wrong burst result")
                        total+=1
            log("burst accepted",total-3,"of 24")
            await wait(lambda:done(total),"burst receipts")
        (root/"close-Q21").touch()
        await wait(lambda:(root/"closed-Q21.json").exists(),"Q21 closed")
        proxy.terminate()
        proxy.wait(10)
        require(done(total) and settled(),"unresolved before rollback")
        saved=rows()
        shutil.copytree(journal.parent,root/"backup")
        proxy=start("old.exe")
        await asyncio.sleep(2)
        require(proxy.poll() is None and rows()==saved,"rollback journal mismatch")
        (root/"start-Q06").touch()
        current=await ready("Q06")
        old={i["instance"] for i in s["instances"] if i["fresh"]}
        require(any(i["fresh"] and i["instance"] not in old and i["epf_version"].endswith("Q06")
                    for i in current["instances"]),"no new 1C instance")
        log("new form, channel session changed",current["session"]!=sid)
        await query(74)
        await wait(lambda:done(total+1),"Q06 receipt")
        require(rows()[:total]==saved and config.read_text()==initial,"changed history or settings")
        (root/"close-Q06").touch()
        await wait(lambda:(root/"closed-Q06.json").exists(),"Q06 closed")
        log("PASS")
    finally:
        (root/"stop").touch()
        if proxy and proxy.poll() is None:
            proxy.terminate()
            proxy.wait(10)
        if client:
            log("client exit",client.wait(130))


if __name__=="__main__":
    require(sys.argv[1:] in (["--local"],["--local","--burst"],["--rdp"]),"choose --local [--burst] or --rdp")
    asyncio.run(run(sys.argv[1]=="--local","--burst" in sys.argv))
