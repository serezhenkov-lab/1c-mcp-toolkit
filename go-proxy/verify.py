"""Checks the Windows prototype against the legacy Python journal and a live 1C EPF."""
import argparse
import tempfile
from contextlib import closing
import asyncio
import hashlib
import json
import sqlite3
import sys
import uuid
from pathlib import Path

from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client


def prepare(source, target):
    from onec_mcp_toolkit_proxy.operation_journal import OperationJournal

    target.mkdir(parents=True, exist_ok=True)
    dst = target / "operations.sqlite3"
    if dst.exists():
        raise ValueError("Use a fresh journal-copy directory")
    digest = hashlib.sha256(source.read_bytes()).hexdigest()
    with closing(sqlite3.connect(source.resolve().as_uri() + "?mode=ro", uri=True)) as old, closing(sqlite3.connect(dst)) as copy:
        old.backup(copy)
        legacy_ids = list(copy.execute("select channel,id from operations where channel in ('core-http','core-file')"))
    assert legacy_ids, "Fixture needs prior Python operations"
    journal = OperationJournal(target)
    params = {"execution_context": "server", "code": 'Результат = "<проба>&";\n//\u2028контроль'}
    samples = {}
    try:
        for label in ("done", "running", "queued", "awaiting_approval"):
            key = str(uuid.uuid4())
            ident, created = journal.reserve("core-http", key, "execute_code", params)
            assert created
            if label != "queued":
                assert journal.transition(ident, "running")
            if label == "done":
                assert journal.finish(ident, {"success": True, "data": "контроль"})
            if label == "awaiting_approval":
                assert journal.transition(ident, label)
            samples[label] = [key, ident]
        from onec_mcp_toolkit_proxy.runtime_diagnostics import add_execution_diagnostics
        previous = []
        for channel, ident in legacy_ids:
            row = journal.get(channel, ident)
            snap = journal.snapshot(channel, ident)
            add_execution_diagnostics(snap, row, json.loads(row['context'] or '{}').get('diagnostics_enabled',False))
            previous.append(dict(channel=channel, snapshot=snap))
    finally:
        journal.close()
    assert hashlib.sha256(source.read_bytes()).hexdigest() == digest
    (target / "verification.json").write_text(json.dumps(dict(params=params, samples=samples, previous=previous, source_sha256=digest, source=str(source.resolve()))), encoding="utf-8")
    print(f"Copied {len(previous)} original rows; created four control rows with the Python OperationJournal.")


async def call(url, name, **args):
    async with streamablehttp_client(url) as (reader, writer, _):
        async with ClientSession(reader, writer) as client:
            await client.initialize()
            assert name in {tool.name for tool in (await client.list_tools()).tools}
            reply = await client.call_tool(name, args)
            if reply.isError:
                raise RuntimeError(reply.content)
            value = reply.structuredContent["result"]
            assert value == json.loads(reply.content[0].text)
            return value


async def query(base, channel):
    marker = uuid.uuid4().hex
    reply = await call(base + "?channel=" + channel, "execute_query", query="ВЫБРАТЬ &Метка КАК Ответ", params={"Метка": marker}, include_schema=True)
    assert reply.get("success") and reply["data"] == [{"Ответ": marker}], reply
    assert "Строка" in reply["schema"]["columns"][0]["types"], reply
    print(json.dumps(dict(channel=channel, marker=marker, response=reply["data"], column_type="Строка"), ensure_ascii=False))


def legacy_snapshots(fixture, source):
    sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
    from onec_mcp_toolkit_proxy.operation_journal import OperationJournal
    from onec_mcp_toolkit_proxy.runtime_diagnostics import add_execution_diagnostics
    assert hashlib.sha256(source.read_bytes()).hexdigest() == fixture["source_sha256"]
    with tempfile.TemporaryDirectory() as tmp:
        db = Path(tmp) / "operations.sqlite3"
        with closing(sqlite3.connect(source.resolve().as_uri() + "?mode=ro", uri=True)) as old, closing(sqlite3.connect(db)) as target:
            old.backup(target)
        journal = OperationJournal(tmp)
        try:
            result = []
            for entry in fixture["previous"]:
                channel = entry["channel"]
                ident = entry["snapshot"]["operation_id"]
                row = journal.get(channel, ident)
                snap = journal.snapshot(channel, ident)
                add_execution_diagnostics(snap, row, json.loads(row["context"] or "{}").get("diagnostics_enabled",False))
                result.append(dict(channel=channel,snapshot=snap))
            return result
        finally:
            journal.close()


async def journal_check(base, directory, source=None):
    fixture = json.loads((directory / "verification.json").read_text(encoding="utf-8"))
    url = base + "?channel=core-http"
    source = source or (Path(fixture["source"]) if fixture.get("source") else None)
    previous = legacy_snapshots(fixture,source) if source else fixture["previous"]
    for entry in previous:
        old = entry["snapshot"]
        actual = await call(base + "?channel=" + entry["channel"], "get_operation", operation_id=old["operation_id"])
        assert all(actual[k] == v for k, v in old.items()), (entry["channel"], old["operation_id"])
    for state, (key, ident) in fixture["samples"].items():
        status = await call(url, "get_operation", operation_id=ident)
        repeated = await call(url, "execute_code_operation", request_id=key, **fixture["params"])
        assert status == repeated and status["operation_id"] == ident
        if state == "done":
            assert status["status"] == "succeeded" and status["result"]["data"] == "контроль"
        else:
            assert status["status"] == "unknown" and status["error"] == "executor_restarted"
    key, ident = fixture["samples"]["done"]
    conflict = await call(url, "execute_code_operation", request_id=key, code="different")
    assert conflict["error"] == "request_conflict"
    unknown = await call(base+"?channel=core-file", "get_operation", operation_id=ident)
    assert unknown["error"] == "operation_not_found"
    print(f"Matched {len(fixture['previous'])} original snapshots, four repeated IDs, conflict and channel isolation.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=["prepare","query","journal"])
    parser.add_argument("--url", default="http://127.0.0.1:33604/mcp")
    parser.add_argument("--channel", default="core-http")
    parser.add_argument("--directory", type=Path)
    parser.add_argument("--source", type=Path)
    args = parser.parse_args()
    if args.mode == "prepare":
        sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
        prepare(args.source, args.directory)
    elif args.mode == "journal":
        sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
        asyncio.run(journal_check(args.url, args.directory,args.source))
    else:
        asyncio.run(query(args.url, args.channel))
