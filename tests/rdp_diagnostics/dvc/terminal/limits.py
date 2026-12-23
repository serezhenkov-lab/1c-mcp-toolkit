"""Exact DVC REQUEST and RESULT probes for an isolated limits_overlay host."""
import asyncio
import json
import sqlite3
import sys
import time
import uuid

from pair import call, ready
from probe import ClientSession, streamablehttp_client, host, port, journal, name, check, channel_token

REQUEST, RESULT = 1 << 20, 4 << 20


async def run(client, db, mode):
    await ready(client)
    batch = uuid.uuid4().hex
    log = host / "stdout.txt"
    if (host / "stdout2.txt").exists():
        log = host / "stdout2.txt"

    async def query(label, text, params, expected=None, rejection=False, local=False):
        key = batch + "-" + label
        offset = log.stat().st_size
        started = time.monotonic()
        out = await call(client, "execute_query", query=text, params=params, request_id=key)
        ms = round((time.monotonic() - started) * 1000)
        with log.open("rb") as f:
            f.seek(offset)
            lines = [line.split() for line in f.read().decode().splitlines()]
        sizes = [int(x[1]) for x in lines if x[0] == "REQUEST_BYTES"]
        bodies = [int(x[1]) for x in lines if x[0] == "RESULT_BYTES"]
        n, saved = db.execute("""SELECT count(*), count(digest) FROM operations JOIN dvc_delivery
            ON id=operation WHERE channel=? AND request_key=?""", (name, key)).fetchone()
        report = dict(test=label, request=sizes, body=bodies, ms=ms, deliveries=n, digests=saved,
                      result="ok" if out.get("success") else str(out.get("error"))[:100])
        print(report, flush=True)
        with (host / "limits.jsonl").open("a", encoding="utf-8") as file:
            file.write(json.dumps(report) + "\n")
        check(len(sizes) == 1 and len(bodies) == int(not local), "Unexpected wire counters")
        check((n, saved) == ((0, 0) if local else (1, 1)), "Unexpected delivery count")
        if rejection:
            check(out.get("error") == "message_too_large", "Missing limit rejection")
        else:
            check(out.get("success") and out.get("data") == expected, "Response differs")
        return sizes[0], bodies[0] if bodies else 0

    short = "ВЫБРАТЬ 42 КАК Ответ"
    answer = [{"Ответ": 42}]
    overhead, _ = await query("control", short, {}, answer)
    if mode in ("request", "all"):
        for size in (16383, 16384, 16385, REQUEST-1, REQUEST, REQUEST+1):
            reject = size > REQUEST
            length, _ = await query("request-"+str(size), short+" "*(size-overhead), {},
                                    answer, reject, reject)
            check(length == size, "REQUEST size drift")
        await query("after-request", short, {}, answer)

    if mode in ("result", "all"):
        field = "ВЫБРАТЬ &Текст КАК Ответ"
        count = 72
        text = " ОБЪЕДИНИТЬ ВСЕ ".join([field]*count+["ВЫБРАТЬ &Хвост КАК Ответ"])

        async def series(label, base, tail, reject=False):
            params = {"Текст": base, "Хвост": tail}
            values = [{"Ответ": base}]*count + [{"Ответ": tail}]
            _, n = await query(label, text, params, values, reject)
            return n

        size = await series("calibrate", "я"*29000, "x")
        remaining = RESULT - size + 1
        check(1 < remaining < 32000, "Unexpected response overhead")
        for delta in (-1, 0, 1):
            n = await series("result-"+str(RESULT+delta), "я"*29000,
                             "x"*(remaining+delta), delta > 0)
            if delta <= 0:
                check(n == RESULT+delta, "RESULT body size drift")
        await query("after-result", short, {}, answer)
    await ready(client)


async def main():
    mode = sys.argv[1]
    check(mode in ("request", "result", "all", "control"), "Specify test mode")
    db = sqlite3.connect(journal.as_uri()+"?mode=ro", uri=True, isolation_level=None)
    check(db.execute("SELECT count(*) FROM dvc_binding WHERE name=? AND bound=1", (name,)).fetchone()[0] == 1,
          "No binding")
    token = channel_token(db, name)
    async with streamablehttp_client(f"http://127.0.0.1:{port}/mcp?channel={name}",
                                     headers={"Authorization":"Bearer "+token}) as (r, w, _):
        async with ClientSession(r, w) as session:
            await session.initialize()
            await run(session, db, mode)


if __name__ == "__main__":
    asyncio.run(main())
