"""Two real DVC consumers. Never retry a command because an operator is slow."""
import asyncio
from contextlib import AsyncExitStack
import json
import sqlite3
import sys
import time
import uuid

from probe import ClientSession, streamablehttp_client, host, port, journal, name, check, channel_token

channels = [name + "-a", name + "-b"]


async def call(client, tool, **args):
    reply = await client.call_tool(tool, args)
    check(not reply.isError and reply.structuredContent, str(reply.content)[:180])
    return reply.structuredContent["result"]


async def ready(client):
    for _ in range(50):
        state = await call(client, "get_channel_status")
        if state["transport"] == "rdp_dvc" and state["can_dispatch"]:
            return
        await asyncio.sleep(.1)
    raise RuntimeError("Not ready: " + state["reason"])


async def outcome(client, op, label):
    end = time.monotonic() + 210
    previous = None
    while time.monotonic() < end:
        snap = await call(client, "get_operation", operation_id=op)
        status = snap.get("status")
        if status != previous:
            print(label, status, flush=True)
            previous = status
        if status not in {"queued", "awaiting_approval", "running"}:
            return snap
        await asyncio.sleep(.25)
    raise RuntimeError("No final decision; inspect existing operation")


async def scenario(clients, db, confirm):
    a, b = clients
    key = uuid.uuid4().hex
    for client in clients:
        await ready(client)
        tools = {t.name for t in (await client.list_tools()).tools}
        check("execute_code_operation" in tools and "execute_code" not in tools, "Public tool list")

    if not confirm:
        async def series(client, role, base):
            # Return only a constant. The database connection string stays in 1C.
            code = ('Результат = ?(СтрНайти(НРег(СтрокаСоединенияИнформационнойБазы()), '
                    f'"toolkitrdp-{role}") > 0, {base}, 0);')
            submitted = await call(client, "execute_code_operation", request_id=key + "-db",
                                   code=code, execution_context="server", wait_timeout_ms=3000)
            check("operation_id" in submitted, str(submitted)[:140])
            snap = await outcome(client, submitted["operation_id"], role)
            check(snap["status"] == "succeeded" and snap["result"].get("data") == base, str(snap.get("result"))[:180])
            for i in range(25):
                value = base + i
                out = await call(client, "execute_query", request_id=f"{key}-q{i}",
                                 query=f"ВЫБРАТЬ {value} КАК Ответ")
                check(out.get("data") == [{"Ответ": value}], str(out)[:140])
            await ready(client)
            return snap["operation_id"]

        ids = await asyncio.gather(series(a, "a", 100), series(b, "b", 200))
        check(ids[0] != ids[1], "Shared operation")
        for i in range(2):
            other = await call(clients[i], "get_operation", operation_id=ids[1-i])
            check(other.get("error") == "operation_not_found", "Foreign operation visible")
            own = await call(clients[i], "get_operation_by_request_id", request_id=key + "-db")
            check(own["operation_id"] == ids[i], "Wrong channel")
        rows = db.execute("""SELECT channel,count(*),count(digest),min(created),max(updated)
            FROM operations JOIN dvc_delivery ON id=operation
            WHERE request_key LIKE ? GROUP BY channel ORDER BY channel""", (key + "-q%",)).fetchall()
        check([r[:3] for r in rows] == [(c, 25, 25) for c in channels], str(rows))
        overlap = min(r[4] for r in rows) - max(r[3] for r in rows)
        check(overlap > 0, "No overlap")
        print("Verified independent bases, 25+25 concurrent queries, shared keys and result isolation.",
              "Overlap seconds:", round(overlap, 3), flush=True)
        return

    # A and B deliberately share a key. The 1C scanner flags Вычислить.
    args = [dict(request_id=key, code=f'Результат = Вычислить("660 + {i}");',
                 execution_context="server", wait_timeout_ms=0) for i in (1, 2)]
    print("A: decline 660 + 1. B: allow 660 + 2 once.", flush=True)
    ops = await asyncio.gather(*(call(c, "execute_code_operation", **p) for c, p in zip(clients, args)))
    check(all(op.get("operation_id") for op in ops), str(ops)[:200])
    ids = [op["operation_id"] for op in ops]
    check(ids[0] != ids[1], "Channel collision")
    for client, p, op in zip(clients, args, ids):
        again = await call(client, "execute_code_operation", **p)
        check(again.get("operation_id") == op, "Duplicate dispatch")
    results = await asyncio.gather(*(outcome(c, op, ch[-1]) for c, op, ch in zip(clients, ids, channels)))
    for snap in results:
        body = snap.get("result") or {}
        print(snap.get("status"), body.get("rejection_reason"), str(body.get("data"))[:25],
              str(body.get("error", ""))[:180], flush=True)
    check(results[0]["status"] == "rejected" and results[0]["result"]["rejection_reason"] == "user_declined",
          "A must be rejected")
    check(results[1]["status"] == "succeeded" and results[1]["result"]["data"] == 662, "B must return 662")
    for client, p, op in zip(clients, args, ids):
        await ready(client)
        prior = await call(client, "execute_code_operation", **p)
        check(prior["operation_id"] == op, "Replay created a new operation")
        conflict = await call(client, "execute_code_operation", **dict(p, code="Результат = 0;"))
        check(conflict.get("error") == "request_conflict", "Missing key conflict")
        out = await call(client, "execute_query", query="ВЫБРАТЬ 42 КАК Ответ")
        check(out.get("data") == [{"Ответ": 42}], "Channel stuck")
        await ready(client)
    rows = db.execute("""SELECT state,event_seq,digest IS NOT NULL FROM operations
                         JOIN dvc_delivery ON operation=id WHERE request_key=? ORDER BY channel""", (key,)).fetchall()
    check(rows == [("rejected", 1, 1), ("succeeded", 2, 1)], str(rows))
    print("Verified decline, single approval, same-key retry, conflict, ACK and readiness on both channels.")


async def check_one_time(b):
    """Run after a one-time approval. Same code with a fresh key must ask again."""
    await ready(b)
    args = dict(request_id=uuid.uuid4().hex, code='Результат = Вычислить("660 + 2");',
                execution_context="server", wait_timeout_ms=0)
    submitted = await call(b, "execute_code_operation", **args)
    check("operation_id" in submitted, str(submitted)[:140])
    snap = await outcome(b, submitted["operation_id"], "b")
    check(snap["status"] == "rejected" and snap["result"].get("rejection_reason") == "user_declined",
          "Expected a new prompt and explicit refusal")
    await ready(b)
    print("New request ID, same expression: user_declined. Channel ready.")


async def main():
    db = sqlite3.connect(journal.as_uri() + "?mode=ro", uri=True, isolation_level=None)
    row = db.execute("""SELECT count(*),count(distinct db),count(distinct binding)
        FROM dvc_binding WHERE name IN (?,?) AND bound=1""", channels).fetchone()
    if row != (2, 2, 2):
        print("Waiting for two distinct bindings:", row)
        return
    async with AsyncExitStack() as stack:
        clients = []
        for channel in channels:
            token = channel_token(db, channel)
            url = f"http://127.0.0.1:{port}/mcp?channel={channel}"
            r, w, _ = await stack.enter_async_context(
                streamablehttp_client(url, headers={"Authorization": "Bearer " + token}))
            client = await stack.enter_async_context(ClientSession(r, w))
            await client.initialize()
            clients.append(client)
        if "--check-once" in sys.argv:
            await check_one_time(clients[1])
        else:
            await scenario(clients, db, "--confirm" in sys.argv)


if __name__ == "__main__":
    asyncio.run(main())
