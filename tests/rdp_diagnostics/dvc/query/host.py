"""Single-use SDK -> isolated GoProxy -> local pipe -> DVC -> Native API stand."""
import argparse
import asyncio
from contextlib import closing
import csv
import hashlib
import http.client
import json
import os
from pathlib import Path
import socket
import subprocess
import threading
import time
import uuid

import win32file
import win32pipe
from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client

root = Path(__file__).resolve().parents[4] / ".local/rdp061query"
query = "ВЫБРАТЬ 42 КАК Ответ"


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def read(name):
    return json.loads((root / name).read_text(encoding="utf-8-sig"))


def put(name, value):
    (root / name).write_text(json.dumps(value), encoding="utf-8")


def receive(pipe):
    code, data = win32file.ReadFile(pipe, 1500)
    check(not code and data, "Invalid pipe frame")
    return data


def connect(pipe):
    win32pipe.ConnectNamedPipe(pipe, None)
    check(receive(pipe).decode() == read("pair.json")["hello"], "Wrong build")
    return win32pipe.GetNamedPipeClientProcessId(pipe)


RECOVERY=("inflight","crash","timeout")


def recover(pipe, pid, local, folder, job, mode, sdk_done):
    deadline=time.monotonic()+25
    while not (folder/"prepared.json").exists():
        check(time.monotonic()<deadline,"No execution proof from 1C")
        time.sleep(.05)
    proof=read(folder/"prepared.json")
    key=job["id"]
    check(proof["id"]==key and proof["executions"]==1,"Invalid execution proof")
    if mode=="timeout":
        check(receive(pipe)==b"pending","Expected pending marker only")
        print("Saved, waiting for the actual GoProxy deadline",flush=True)
        check(sdk_done.wait(205),"No command timeout")
        return fetch_saved(pipe,folder,job,proof,0,False)
    if not local or mode=="crash":
        try:
            receive(pipe)
        except Exception as exc:
            if getattr(exc,"winerror",None) not in (109,232,233):
                raise
        else:
            raise RuntimeError("Unexpected response before disconnect")
    lost=time.monotonic()
    print("Disconnected with pending result",flush=True)
    win32pipe.DisconnectNamedPipe(pipe)
    new_pid=connect(pipe)
    if mode=="crash":
        check((pid!=new_pid)==local,"Unexpected pipe client after 1C restart")
    else:
        check(local or pid!=new_pid,"Expected new mstsc")
    gap=round((time.monotonic()-lost)*1000)
    print("Reconnected",gap,flush=True)
    return fetch_saved(pipe,folder,job,proof,gap,pid!=new_pid)


def fetch_saved(pipe,folder,job,proof,gap,changed):
    key=job["id"]
    def exchange(msg):
        frame=json.dumps(msg,ensure_ascii=False).encode()
        check(win32file.WriteFile(pipe,frame)==(0,len(frame)),"Recovery write")
        return receive(pipe)
    check(exchange({"fetch":str(uuid.uuid4())})==b"rejected","Unknown ID accepted")
    saved=exchange({"fetch":key})
    check(hashlib.sha256(saved).hexdigest().upper()==proof["hash"],"Saved result changed")
    check(exchange(job)==saved,"Duplicate did not return the same response")
    check(exchange(dict(job,params={}))==b"rejected","Conflicting job accepted")
    check(exchange({"fetch":key})==saved,"Result lost before acknowledgement")
    put(folder/"recovery.json",dict(gap_ms=gap,changed=changed,matched=3,rejected=2))
    return saved


def bridge(pipe, port, pairs, ready, errors, total, mode, local, resumed, folder, sdk_done):
    try:
        pid=connect(pipe)
        metrics=[]
        hello = time.perf_counter()
        seen = set()
        with closing(http.client.HTTPConnection("127.0.0.1", port, timeout=35)) as conn:
            while len(pairs) < total:
                if mode=="reconnect" and len(pairs)==21 and not resumed.is_set():
                    print("DISCONNECT NOW",pid,flush=True)
                    if not local:
                        while True:
                            try:
                                win32pipe.PeekNamedPipe(pipe,0)
                            except Exception as exc:
                                if getattr(exc,"winerror",None) in (109,232,233):
                                    break
                                raise
                            time.sleep(.1)
                    lost=time.monotonic()
                    print("Pipe disconnected",flush=True)
                    win32pipe.DisconnectNamedPipe(pipe)
                    new_pid=connect(pipe)
                    check(local or pid!=new_pid,"Expected a new mstsc process")
                    gap=round((time.monotonic()-lost)*1000)
                    print("Reconnected",new_pid,gap,flush=True)
                    put(folder/"reconnected.json",dict(gap_ms=gap,changed=pid!=new_pid))
                    conn.close()
                    resumed.set()
                ready.set()
                conn.request("GET", "/1c/poll?channel=dvc61&timeout=20")
                response = conn.getresponse()
                frame = response.read()
                if response.status == 204:
                    continue
                check(response.status == 200, f"Poll status {response.status}")
                job = json.loads(frame)
                if not pairs:
                    print("Dispatched",job["tool"],list(job["params"]),flush=True)
                expected = dict(query=query,limit=100,include_schema=False,params={})
                check(job["tool"] == "execute_query" and job["params"] == expected
                      and job["id"] not in seen and len(frame) < 1500,
                      f"Unexpected job, fields {list(job.get('params', {}))}")
                # Forward the original SDK arguments. REST applies the same defaults.
                job["params"] = {"query":job["params"]["query"]}
                frame = json.dumps(job,ensure_ascii=False).encode()
                seen.add(job["id"])
                begin = time.perf_counter()
                if not pairs:
                    print("Hello to first write (ms)",round((begin-hello)*1000,3),flush=True)
                check(win32file.WriteFile(pipe, frame) == (0, len(frame)), "Pipe write")
                if mode in RECOVERY:
                    payload=recover(pipe,pid,local,folder,job,mode,sdk_done)
                    conn.close()
                    conn.request("GET","/health")
                    pending=json.loads(conn.getresponse().read())["pending_commands"]
                    check(pending==1,"Expected one pending command")
                else:
                    payload=receive(pipe)
                if payload.startswith((b"read-error-",b"short-frame",b"bad-frame")):
                    raise RuntimeError(payload[:40].decode("ascii"))
                if not pairs:
                    print("Received",len(payload),flush=True)
                ms = (time.perf_counter()-begin)*1000
                reply = json.loads(payload)
                check(reply["id"] == job["id"] and reply["status"] == 200,
                      f"Unexpected ID or REST status {reply['status']}")
                body = json.loads(reply["body"].lstrip("\ufeff"))
                check(body.get("success") and body.get("data") == [{"Ответ":42}],
                      f"Unexpected result {list(body)}")
                if mode in ("soak","reconnect"):
                    m=reply["metrics"]
                    check(m["epoch"]==int(resumed.is_set()),"Unexpected channel epoch")
                    metrics.append(dict(id=job["id"],**m))
                    put(folder/"metrics.json",metrics)
                pairs.append(dict(id=job["id"], request_bytes=len(frame), reply_bytes=len(payload),
                                  component_ms="" if mode in RECOVERY else reply["us"]/1000, bridge_ms=round(ms,3)))
                body["id"] = job["id"]
                conn.request("POST", "/1c/result?channel=dvc61", json.dumps(body).encode(),
                             {"Content-Type":"application/json"})
                res = conn.getresponse()
                check(res.status == 200 and json.loads(res.read())["success"], "Result rejected")
                if mode in RECOVERY:
                    conn.request("GET","/health")
                    remaining=json.loads(conn.getresponse().read())["pending_commands"]
                    check(remaining==0,"Late result did not free the lane")
                    put(folder/"lane.json",dict(before=pending,after=remaining))
                    check(sdk_done.wait(10),"SDK did not finish")
                    ack=json.dumps({"ack":job["id"]}).encode()
                    check(win32file.WriteFile(pipe,ack)==(0,len(ack)),"SDK ack write")
                    deadline=time.monotonic()+20
                    while not (folder/"closed").is_file() and time.monotonic()<deadline:
                        time.sleep(.1)
    except Exception as exc:
        print("Bridge error",repr(exc),flush=True)
        errors.append(exc)
    finally:
        pipe.Close()


async def sdk(port,timeout_test=False):
    async with streamablehttp_client(f"http://127.0.0.1:{port}/mcp?channel=dvc61") as (r,w,_):
        async with ClientSession(r,w) as session:
            await session.initialize()
            try:
                result = await session.call_tool("execute_query", {"query":query})
            except Exception as exc:
                if not timeout_test or "deadline exceeded" not in str(exc).lower():
                    raise
                return
            if timeout_test:
                check(result.isError and "deadline exceeded" in str(result.content).lower(),
                      "Expected the GoProxy command deadline")
                return
            check(not result.isError and result.structuredContent["result"]["data"] == [{"Ответ":42}],
                  "SDK result mismatch")


async def main(local, series=None, mode=None):
    total = 62 if mode=="reconnect" else (41 if series is None else 21)
    if mode in RECOVERY: total=1
    sdk_done=threading.Event()
    resumed=threading.Event()
    for name, sha in read("manifest.json")["files"].items():
        check(hashlib.sha256((root/name).read_bytes()).hexdigest()==sha,name)
    folder = root / uuid.uuid4().hex
    folder.mkdir()
    for name in ("start.json","ready.json","stop"):
        if (root/name).exists():
            (root/name).rename(folder/("previous-"+name))
    with socket.socket() as sock:
        sock.bind(("127.0.0.1",0))
        port=sock.getsockname()[1]
    config = folder/"config.json"
    config.write_text(json.dumps(dict(port=port,channels=[],auto_register=False,
                                     monitor={"enabled":False},mcp_discovery_channels=["dvc61"])))
    pipe=win32pipe.CreateNamedPipe(read("pair.json")["pipe"],win32pipe.PIPE_ACCESS_DUPLEX | 0x80000,
          win32pipe.PIPE_TYPE_MESSAGE | win32pipe.PIPE_READMODE_MESSAGE | 8,1,4096,4096,0,None)
    pairs, errors, ready = [], [], threading.Event()
    proxy=subprocess.Popen([root/"proxy.exe","-config",config,"-http-channel","dvc61",
                             "-journal-copy",folder/"journal/operations.sqlite3"],
                            cwd=folder,creationflags=subprocess.CREATE_NO_WINDOW,
                            env={**os.environ,"LOCALAPPDATA":str(folder)})
    client=None
    try:
        threading.Thread(target=bridge,args=(pipe,port,pairs,ready,errors,total,mode,local,resumed,folder,sdk_done),daemon=True).start()
        put("start.tmp",dict(id=folder.name,local=local,series=series,mode=mode))
        (root/"start.tmp").rename(root/"start.json")
        print("Ready",folder.name,flush=True)
        if local:
            flags=["-DiskTest"] if mode in ("crash","timeout") else []
            client=subprocess.Popen(["pwsh.exe","-NoProfile","-File",root/"client.ps1","-LocalTest",*flags])
        start=time.monotonic()
        preflight=None
        while not ready.is_set() or not (root/"ready.json").exists():
            if errors:
                raise errors[0]
            check(proxy.poll() is None and (not client or client.poll() is None),"Stand exited")
            if (root/"ready.json").exists() and preflight is None:
                preflight=time.monotonic()
            check(time.monotonic()-(preflight or start) < (120 if preflight else 1800),"Open timeout")
            await asyncio.sleep(.2)
        info=read("ready.json")
        check(info["id"]==folder.name and info["userChecked"] and info["remote"]!=local,"Wrong preflight")
        put(folder/"ready.json",info)
        print("Connected",info["version"],flush=True)
        with (folder/"timings.csv").open("w",newline="") as f:
            for i in range(total):
                if mode=="reconnect" and i==21:
                    deadline=time.monotonic()+300
                    while not resumed.is_set():
                        if errors: raise errors[0]
                        check(time.monotonic()<deadline,"Reconnect timeout")
                        await asyncio.sleep(.05)
                pause = 4 if not local and (i>20 or (series==1 and i>0)) else 0
                if mode:
                    pause=(2 if local else 120) if i==1 else 0
                if pause:
                    await asyncio.sleep(pause)
                start=time.perf_counter()
                job=asyncio.create_task(sdk(port,mode=="timeout"))
                while not job.done():
                    await asyncio.wait([job],timeout=.1)
                    if errors:
                        job.cancel()
                        raise errors[0]
                    check(time.perf_counter()-start < (205 if mode=="timeout" else 175 if mode in RECOVERY else 30),"SDK timeout")
                await job
                ms=(time.perf_counter()-start)*1000
                if mode=="timeout":
                    check(179000<=ms<=205000,"Unexpected deadline")
                    put(folder/"deadline.json",dict(sdk_ms=round(ms,3),outcome="deadline exceeded"))
                    sdk_done.set()
                    deadline=time.monotonic()+15
                    while not pairs:
                        if errors: raise errors[0]
                        check(time.monotonic()<deadline,"No late response")
                        await asyncio.sleep(.05)
                check(len(pairs)==i+1,"Request count mismatch")
                row=dict(index=i,pause_s=pause,sdk_ms=round(ms,3),**pairs[i])
                if not i:
                    writer=csv.DictWriter(f,fieldnames=row.keys())
                    writer.writeheader()
                writer.writerow(row)
                f.flush()
                print(i,row["sdk_ms"],row["bridge_ms"],row["component_ms"],flush=True)
        (folder/"sdk-complete").touch()
        sdk_done.set()
        if mode in RECOVERY:
            deadline=time.monotonic()+25
            while not (folder/"closed").exists():
                if errors: raise errors[0]
                check(time.monotonic()<deadline,"Missing final proof")
                await asyncio.sleep(.1)
            before,after=read(folder/"prepared.json"),read(folder/"confirmed.json")
            check((before.pop("pid")!=after.pop("pid"))==(mode=="crash"),"Wrong 1C process")
            check(before==after,"Execution count or proof changed")
            print("Confirmed",mode,"1 execution, 3 identical responses, 2 rejections, lane released",flush=True)
            return
    finally:
        (root/"stop").touch()
        proxy.terminate()
        proxy.wait(10)
        if client:
            client.wait(15)
    if series==0 or (not local and series is None):
        for _ in range(60):
            if (folder/"closed").is_file():
                if series is None:
                    receipt=folder/"forwarded-41.txt"
                    check(receipt.is_file(),
                          "41 SDK results but no forwarded:41 confirmation. Check the DLL loaded in mstsc.")
                    check(receipt.read_text()==pairs[-1]["id"],
                          "Terminal did not confirm the final SDK request ID")
                    print("Confirmed forwarded:41, matching SDK ID",flush=True)
                return
            await asyncio.sleep(.5)
        raise RuntimeError("Client did not confirm shutdown")


if __name__ == "__main__":
    parser=argparse.ArgumentParser()
    parser.add_argument("--local",action="store_true")
    modes=parser.add_mutually_exclusive_group()
    modes.add_argument("--split",action="store_true")
    modes.add_argument("--reconnect",dest="mode",action="store_const",const="reconnect")
    modes.add_argument("--soak",dest="mode",action="store_const",const="soak")
    modes.add_argument("--inflight",dest="mode",action="store_const",const="inflight")
    modes.add_argument("--disk",action="store_true")
    modes.add_argument("--crash",dest="mode",action="store_const",const="crash")
    modes.add_argument("--timeout",dest="mode",action="store_const",const="timeout")
    args=parser.parse_args()
    for mode in (["crash","timeout"] if args.disk else [args.mode]):
        for series in ([0,1] if args.split else [None]):
            asyncio.run(main(args.local,series,mode))
