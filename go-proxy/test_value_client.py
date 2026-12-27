"""Run unit tests normally, or --proxy PATH for the private Windows GoProxy smoke test."""
import argparse
import asyncio
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import AsyncMock, patch

import httpx
from mcp import ClientSession

from value_client import MonitorError, ValueClient, _TaskSession


class AdapterTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.client = ValueClient(60999)
        self.requests = []
        self.status = 200
        real_client = httpx.AsyncClient

        def response(req):
            self.requests.append(req)
            if self.status != 200:
                return httpx.Response(self.status, text="sensitive error", headers={"Location": "/other"})
            return httpx.Response(200, json={
                "/ui/login": {"token": "test-token"},
                "/ui/agent/summary": {"total": {}, "tools": {}},
                "/ui/agent/feedback": {"accepted": True},
                "/mcp": {},
            }[req.url.path], headers={"Set-Cookie": "test=isolated; Path=/"})

        def create(**kwargs):
            self.assertFalse(kwargs["trust_env"])
            self.assertFalse(kwargs["follow_redirects"])
            return real_client(transport=httpx.MockTransport(response), **kwargs)

        patcher = patch("value_client.httpx.AsyncClient", side_effect=create)
        patcher.start()
        self.addCleanup(patcher.stop)

    async def test_credentials_and_payloads(self):
        await self.client.login("проба")
        task = self.client.new_task()
        await task.feedback("a", "execute_query", "helped")
        await task.feedback("b", "execute_query", "workaround")
        await self.client.new_task().feedback("a", "execute_query", "missing")
        await self.client.summary(from_day="2026-12-26", to_day="2026-12-27", channel="a",
                                  tool="execute_query", project="~")
        login, *api = self.requests
        self.assertEqual(login.headers["origin"], "http://127.0.0.1:60999")
        self.assertEqual(login.headers["content-type"], "text/plain")
        self.assertNotIn("authorization", login.headers)
        self.assertEqual(login.content, "проба".encode())
        for r in api:
            self.assertEqual(r.method, "POST")
            self.assertEqual(r.headers["host"], "127.0.0.1:60999")
            self.assertEqual(r.url.query, b"")
            self.assertEqual(r.headers["content-type"], "application/json")
            self.assertEqual(r.headers["authorization"], "Bearer test-token")
            self.assertNotIn("origin", r.headers)
            self.assertNotIn("cookie", r.headers)
        a, b, c, filters = [json.loads(r.content) for r in api]
        self.assertEqual(set(a), {"task", "tool", "channel", "rating"})
        self.assertRegex(a["task"], r"^[0-9a-f]{64}$")
        self.assertEqual(a["task"], b["task"])
        self.assertNotEqual(a["task"], c["task"])
        self.assertEqual(filters, {"from": "2026-12-26", "to": "2026-12-27", "channel": "a",
                                   "tool": "execute_query", "project": "~"})

    async def test_sdk_meta_not_arguments(self):
        task = self.client.new_task()
        session = _TaskSession(None, None, task._key)
        with patch.object(ClientSession, "call_tool", new=AsyncMock()) as call:
            arguments, meta = {"limit": 1}, {"custom": True}
            await session.call_tool("execute_query", arguments, meta=meta)
            call.assert_awaited_once_with("execute_query", {"limit": 1},
                                          meta={"custom": True, "toolkit.local/task": task._key})
            self.assertEqual(meta, {"custom": True})
            with self.assertRaises(ValueError):
                await session.call_tool("execute_query", {}, meta={"toolkit.local/task": "override"})

    async def test_no_redirects_retries_or_error_bodies(self):
        await self.client.login("test")
        for status in (307, 401, 403, 404, 503):
            self.status = status
            with self.assertRaises(MonitorError) as err:
                await self.client.new_task().feedback("a", "get_channel_status", "helped")
            self.assertEqual(err.exception.status, status)
            self.assertNotIn("sensitive", str(err.exception))
        self.assertEqual(len(self.requests), 6)

    async def test_mcp_transport_isolated_from_monitor(self):
        await self.client.login("test")
        origin = "http://127.0.0.1:60999"
        async with self.client._mcp_factory("a", None)() as client:
            self.assertEqual(client.max_redirects, 0)
            await client.get(origin + "/mcp?channel=a")
            await client.post(origin + "/mcp?sessionid=1")
            for url in (origin + "/ui/login", origin + "/mcp?channel=b", "http://127.0.0.1:61000/mcp"):
                with self.assertRaises(ValueError):
                    await client.post(url)
        async with self.client._mcp_factory("a", "channel-token")() as client:
            await client.get(origin + "/mcp?channel=a")
        self.assertEqual(len(self.requests), 4)
        for req in self.requests[1:3]:
            self.assertNotIn("authorization", req.headers)
            self.assertNotIn("cookie", req.headers)
            self.assertNotIn("origin", req.headers)
        self.assertEqual(self.requests[-1].headers["authorization"], "Bearer channel-token")

    async def test_reject_unexpected_input(self):
        for port in ("127.0.0.1:6004", 0, 65536, True):
            with self.assertRaises(ValueError):
                ValueClient(port)
        with self.assertRaises(MonitorError):
            await self.client.summary()
        with self.assertRaises(ValueError):
            async with self.client.session("other&channel=hidden"):
                self.fail()
        with self.assertRaises(ValueError):
            await self.client.new_task().feedback("a", "execute_query", "free text")
        for opts in ({"from_day": "2026-02-29"}, {"from_day": "2026-12-26", "to_day": "2026-12-26"},
                     {"channel": "../hidden"}, {"project": "free text"}):
            with self.assertRaises(ValueError):
                await self.client.summary(**opts)
        self.assertFalse(self.requests)


async def smoke(exe):
    """No 1C connection. All state, including the monitor database, is disposable."""
    from cryptography.hazmat.primitives.kdf.argon2 import Argon2id

    channel, project, tool = "qa-value", "qa-project", "get_channel_status"
    password = secrets.token_hex(24)
    password_hash = Argon2id(salt=secrets.token_bytes(16), length=32, iterations=2, lanes=1,
                             memory_cost=19456).derive_phc_encoded(password.encode())
    with tempfile.TemporaryDirectory(prefix="qa055-") as tmp:
        work = Path(tmp)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        config = work / "config.json"
        config.write_text(json.dumps({"port": port, "channels": [], "monitor": {
            "enabled": True, "use_password": True, "password_hash": password_hash,
            "channels": {channel: {"connection": "http", "project": project}},
        }}), encoding="utf-8")
        proxy = subprocess.Popen(
            [exe.resolve(strict=True), "-config", config, "-http-channel", channel,
             "-exchange", work / "exchange", "-journal-copy", work / "journal" / "operations.sqlite3"],
            cwd=work, env={**os.environ, "LOCALAPPDATA": tmp}, creationflags=subprocess.CREATE_NO_WINDOW,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        try:
            for _ in range(100):
                if proxy.poll() is not None:
                    raise RuntimeError("Test proxy exited")
                with socket.socket() as sock:
                    sock.settimeout(.1)
                    if not sock.connect_ex(("127.0.0.1", port)):
                        break
                await asyncio.sleep(.05)
            else:
                raise TimeoutError("Test proxy did not start")
            monitor = ValueClient(port)
            await monitor.login(password)
            task = monitor.new_task()
            for transport in ("http", "sse"):
                async with task.session(channel, transport=transport) as session:
                    result = await session.call_tool(tool, {})
                    assert not result.isError
            async with monitor.session(channel) as plain:
                result = await plain.call_tool(tool, {})
                assert not result.isError
            for _ in range(100):
                report = await monitor.summary(channel=channel, tool=tool, project=project)
                total = report["total"]
                if total["calls"] == 3 and not total["active"]:
                    break
                await asyncio.sleep(.05)
            else:
                raise TimeoutError("Monitor did not finish three calls")
            assert total["linked_calls"] == 2 and total["unlinked_calls"] == 1
            assert total["tasks"] == 1 and total["rated_tasks"] == 0
            for rating in ("helped", "workaround", "workaround"):
                await task.feedback(channel, tool, rating)
            async def expect_hidden(request):
                try:
                    await request
                except MonitorError as exc:
                    assert exc.status == 404
                else:
                    raise AssertionError("Unexpected access")

            await expect_hidden(monitor.new_task().feedback(channel, tool, "helped"))
            await expect_hidden(task.feedback("hidden", tool, "helped"))
            await expect_hidden(monitor.summary(channel="hidden"))
            result = await monitor.summary()
            total = result["total"]
            assert total["calls"] == 3 and total["tasks"] == total["rated_tasks"] == total["workaround"] == 1
            assert total["success_with_workaround"] == 1 and total["helped"] == 0
            assert all(v not in json.dumps(result) for v in (password, task._key, monitor._token, project, channel))
            print("GoProxy SDK HTTP + SSE OK. 3 calls, 2 linked, 1 task, 1 rating.")
        finally:
            if proxy.poll() is None:
                proxy.terminate()
            proxy.wait(timeout=10)


if __name__ == "__main__":
    if "--proxy" in sys.argv:
        parser = argparse.ArgumentParser(description=__doc__)
        parser.add_argument("--proxy", type=Path, required=True)
        asyncio.run(asyncio.wait_for(smoke(parser.parse_args().proxy), 45))
    else:
        unittest.main()
