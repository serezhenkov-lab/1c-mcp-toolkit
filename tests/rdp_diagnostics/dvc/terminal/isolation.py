"""TASK-067. Only the two disposable -Pair channels, only constant queries."""
import asyncio
from contextlib import AsyncExitStack
import sqlite3
import sys
import uuid

import httpx

from pair import call, channels, ready
from probe import ClientSession, channel_token, check, host, journal, port, streamablehttp_client


async def main():
    db = sqlite3.connect(journal.as_uri()+"?mode=ro", uri=True, isolation_level=None)
    rows = db.execute("SELECT count(distinct db),count(distinct binding),count(distinct generation) "
                      "FROM dvc_binding WHERE name IN (?,?) AND bound=1", channels).fetchone()
    check(rows == (2, 2, 2), "Need two live test bindings")
    tokens = [channel_token(db, c) for c in channels]
    check(tokens[0] != tokens[1], "Shared credential")
    base = f"http://127.0.0.1:{port}"
    urls = [base+"/mcp?channel="+c for c in channels]
    batch = uuid.uuid4().hex

    def auth(token):
        return {"Authorization": "Bearer "+token}

    async with AsyncExitStack() as stack:
        http = await stack.enter_async_context(httpx.AsyncClient(trust_env=False))
        clients = []
        sessions = []
        for i, url in enumerate(urls):
            r, w, sid = await stack.enter_async_context(streamablehttp_client(url, headers=auth(tokens[i])))
            client = await stack.enter_async_context(ClientSession(r, w))
            await client.initialize()
            await ready(client)
            clients.append(client)
            sessions.append(sid())
        check(all(sessions) and sessions[0] != sessions[1], "Missing independent MCP sessions")

        if "--resume" in sys.argv:
            previous = db.execute("""SELECT channel,id,request_key,origin,generation FROM operations
                JOIN dvc_delivery ON operation=id JOIN dvc_binding b ON b.binding=dvc_delivery.binding
                WHERE channel IN (?,?) AND origin<>generation AND digest IS NOT NULL""",channels).fetchall()
            check({row[0] for row in previous} == set(channels), "Need new generations on both channels")
            for channel, op, key, _, _ in previous:
                i = channels.index(channel)
                own = await call(clients[i], "get_operation", operation_id=op)
                by_key = await call(clients[i], "get_operation_by_request_id", request_id=key)
                foreign = await call(clients[1-i], "get_operation", operation_id=op)
                check(own.get("result", {}).get("data") == [{"Ответ": 670+i}]
                      and by_key.get("operation_id") == op, "Own history missing")
                check(foreign.get("error") == "operation_not_found" and not foreign.get("result"),
                      "Foreign history after reconnect")
            print("Previous generation: verified owner and denial for", len(previous), "operations")

        async def submit(i, key):
            query = f"ВЫБРАТЬ {670+i} КАК Ответ"
            out = await call(clients[i], "execute_query", request_id=key, query=query)
            check(out.get("data") == [{"Ответ": 670+i}], "Wrong marker")
            op = await call(clients[i], "get_operation_by_request_id", request_id=key)
            check(op.get("status") == "succeeded" and op["result"]["data"] == out["data"], "Wrong owner")
            return op["operation_id"]

        ids = await asyncio.gather(*(submit(i, batch) for i in range(2)))
        check(ids[0] != ids[1], "Shared operation")
        for i in range(2):
            j = 1-i
            unique = batch+"-"+str(i)
            await submit(i, unique)
            for tool, args in [("get_operation", {"operation_id": ids[i]}),
                               ("get_operation_by_request_id", {"request_id": unique})]:
                result = await call(clients[j], tool, **args)
                check(result.get("error") == "operation_not_found" and not result.get("result"), "Foreign result")
            for headers in [{}, auth(tokens[j]), auth(tokens[j]) | {"Mcp-Session-Id": sessions[i]}]:
                resp = await http.post(urls[i], headers=headers, json={"jsonrpc":"2.0", "id":1,
                    "method":"tools/call", "params":{"name":"get_operation","arguments":{"operation_id":ids[i]}}})
                check(resp.status_code == 404 and ids[i] not in resp.text, "Channel gate failed")
            for path in ("/1c/poll", "/api/execute_query", "/mcp/message"):
                check((await http.get(base+path+"?channel="+channels[i],headers=auth(tokens[i]))).status_code == 404,
                      "Legacy route exposed")
            check(await submit(i, batch) == ids[i], "Retry duplicated execution")
            await ready(clients[i])
        monitor = auth((host/"rdp/monitor.session").read_text().strip())
        for path in ("channels", "log", "stats"):
            for i, expected in enumerate((200, 404)):
                resp = await http.get(base+"/ui/"+path+"?channel="+channels[i], headers=monitor)
                check(resp.status_code == expected and channels[1] not in resp.text, "Monitor scope")
        check((await http.get(base+"/ui/channels", headers=auth(tokens[0]))).status_code == 401, "SDK token in UI")
        counts = db.execute("""SELECT count(*),count(distinct operation),count(digest)
            FROM dvc_delivery JOIN operations ON operation=id WHERE request_key LIKE ?""",(batch+"%",)).fetchone()
        check(counts == (4,4,4), "Unexpected deliveries")
        print("PASS: 2 sessions, 4 distinct deliveries, 2 retries, 4 foreign lookups, "
              "6 channel denials, 6 legacy denials, monitor A only")


if __name__ == "__main__":
    asyncio.run(main())
