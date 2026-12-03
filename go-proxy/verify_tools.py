"""Exercise a disposable connected 1C demo database using the public MCP interface."""
import argparse
import asyncio
import base64
import json
import uuid
from pathlib import Path

from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client


async def verify(url, report, phase):
    rows = {}
    async with streamablehttp_client(url) as (reader, writer, _):
        async with ClientSession(reader, writer) as client:
            await client.initialize()
            tools = {t.name: t for t in (await client.list_tools()).tools}
            catalog = json.loads(Path(__file__).with_name("catalog.json").read_text(encoding="utf-8"))
            assert set(tools) == {t["name"] for t in catalog}
            for item in catalog:
                tool = tools[item["name"]]
                assert (tool.inputSchema, tool.outputSchema) == (item["inputSchema"], item["outputSchema"])

            async def call(label, name, args, expected=True):
                reply = await client.call_tool(name, args)
                if reply.isError:
                    raise RuntimeError(f"{label}: {str(reply.content)[:250]}")
                if any(c.type == "image" for c in reply.content):
                    image = next(c for c in reply.content if c.type == "image")
                    raw = base64.b64decode(image.data, validate=True)
                    assert image.mimeType == "image/png" and raw.startswith(b"\x89PNG")
                    blocks = reply.structuredContent["result"]
                    picture = blocks[0] if isinstance(blocks, list) else blocks
                    assert picture["type"] == "image" and picture["data"] == image.data
                    value = {"success": True, "png_bytes": len(raw)}
                else:
                    value = reply.structuredContent["result"]
                    assert value == json.loads(reply.content[0].text)
                ok = expected is None or value.get("success") is expected
                rows[label] = {"ok": ok, "tool": name}
                if not ok:
                    rows[label]["error"] = str(value.get("error"))[:300]
                if label in ("code_server","code_client"):
                    rows[label]["value"] = value.get("data")
                    rows[label]["ok"] = value.get("data")==42 or value.get("rejection_reason")=="mode_deny"
                if "png_bytes" in value:
                    rows[label]["png_bytes"] = value["png_bytes"]
                if "operation_id" in value:
                    rows[label].update(operation_id=value["operation_id"], status=value["status"])
                report.write_text(json.dumps(rows, ensure_ascii=False, indent=2), encoding="utf-8")
                print(label, rows[label], flush=True)
                return value

            if phase in ("close", "restart"):
                await call(phase, phase+"_1c_session", {})
                return
            if phase == "operation":
                key = uuid.uuid4().hex
                args = {"request_id": key, "code": "Результат = 41 + 1;", "wait_timeout_ms": 10000}
                snap = await call("submit", "execute_code_operation", args)
                ident = snap["operation_id"]
                retry = await call("repeat", "execute_code_operation", args)
                assert retry["operation_id"] == ident
                current = await call("status","get_operation",{"operation_id": ident})
                print("journal outcome", current["status"], str(current.get("result"))[:180], flush=True)
                assert current["status"] == "succeeded" and current["result"]["data"] == 42
                await call("conflict","execute_code_operation",dict(args,code="Результат = 43;"),False)
                return
            marker = uuid.uuid4().hex
            value = await call("query","execute_query",{"query":"ВЫБРАТЬ &Метка КАК Ответ","params":{"Метка":marker},"include_schema":True})
            assert value["data"] == [{"Ответ": marker}] and value["schema"]["columns"]
            assert value["truncated"] is False
            await call("metadata","get_metadata",{"filter":"Справочник.Номенклатура","limit":2})
            await call("rights","get_access_rights",{"metadata_object":"Справочник.Номенклатура","user_name":"MVPTester"})
            await call("event_log","get_event_log",{"limit":2})
            await call("syntax","get_bsl_syntax_help",{"keywords":["Массив","Добавить"],"limit":2})
            data = await call("lookup_fixture","execute_query",{"query":"ВЫБРАТЬ ПЕРВЫЕ 1 Т.Ссылка КАК Объект ИЗ Справочник.Номенклатура КАК Т"})
            if data.get("data"):
                ref = data["data"][0]["Объект"]
                link = await call("link","get_link_of_object",{"object_description":ref})
                if link.get("data"):
                    await call("object","get_object_by_link",{"link":link["data"]})
                await call("references","find_references_to_object",{"target_object_description":ref,"search_scope":["documents"],"limit_hits":3})
            await call("screenshot","get_screenshot",{"target":"toolkit","scale_percent":20})
            await call("deny","set_approval_mode",{"mode":"deny"})
            await call("code_server","execute_code",{"code":"Результат = 40 + 2;","execution_context":"server"},None)
            await call("code_client","execute_code",{"code":"Результат = 40 + 2;","execution_context":"client"},None)
            await call("ask","set_approval_mode",{"mode":"ask"})
            assert all(row["ok"] for row in rows.values()), rows


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True)
    parser.add_argument("--report", type=Path, required=True)
    parser.add_argument("--phase", choices=["tools","operation","restart","close"], default="tools")
    a = parser.parse_args()
    asyncio.run(verify(a.url,a.report,a.phase))
