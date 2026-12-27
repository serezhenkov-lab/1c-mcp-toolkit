"""Opt-in MCP access to one authenticated, registered local GoProxy lane.

A legacy Python poll or file folder cannot prove the identity of a stopped
debug target. Never mix them with the commands or history of a delegated lane.
"""
import asyncio
from dataclasses import dataclass
import hashlib
import hmac
import json
import re
from uuid import UUID, uuid4

import anyio
import httpx
from jsonschema import Draft202012Validator
from mcp.server.fastmcp import FastMCP
from mcp.server.fastmcp.exceptions import ToolError
from mcp.types import CallToolResult, TextContent, Tool
from referencing import Registry

from .channel_registry import CHANNEL_ID_PATTERN, DEFAULT_CHANNEL, channel_registry
from .consumer_registry import consumer_registry

PROFILE_KEY = "x-toolkit-profile-key"
SETTING = "TOOLKIT_GO_DEBUG_CHANNELS"
PROTOCOL = "2025-11-25"
CLEANUP = frozenset({
    "debug_status", "debug_wait_for_stop", "debug_get_call_stack", "debug_get_variables",
    "debug_continue", "debug_clear_breakpoint", "debug_detach", "debug_measure_stop",
    "debug_measure_clear",
})


@dataclass(frozen=True)
class Binding:
    channel: str
    port: int
    database_id: str
    key_sha256: str

    def accepts(self, keys):
        return (len(keys) == 1 and re.fullmatch(r"[!-~]{32,256}", keys[0]) is not None
                and hmac.compare_digest(self.key_sha256, hashlib.sha256(keys[0].encode("ascii")).hexdigest()))


def bindings(raw, port, files):
    if not raw:
        return {}

    def unique(pairs):
        if len(dict(pairs)) != len(pairs):
            raise ValueError(f"Duplicate field in {SETTING}")
        return dict(pairs)

    try:
        entries = json.loads(raw, object_pairs_hook=unique)
    except ValueError:
        raise ValueError(f"Invalid JSON or duplicate field in {SETTING}") from None
    if not isinstance(entries, dict) or not 1 <= len(entries) <= 128:
        raise ValueError(f"Expected 1 to 128 bindings in {SETTING}")
    occupied = {DEFAULT_CHANNEL, *(name.lower() for name in files)}
    result = {}
    for channel, item in entries.items():
        if (not CHANNEL_ID_PATTERN.fullmatch(channel) or channel.lower() in occupied
                or not isinstance(item, dict) or set(item) != {"port", "database_id", "key_sha256"}
                or type(item["port"]) is not int or not 1 <= item["port"] <= 65535 or item["port"] == port
                or any(not isinstance(item[k], str) or not re.fullmatch("[0-9a-f]{64}", item[k])
                       for k in ("database_id", "key_sha256"))):
            raise ValueError(f"Invalid or conflicting binding in {SETTING}")
        occupied.add(channel.lower())
        result[channel] = Binding(channel, **item)
    return result


class Session:
    """One downstream session owns one upstream session. Never replay a failed call."""

    def __init__(self, binding, *, transport=None):
        self.binding = binding
        self.client = httpx.AsyncClient(base_url=f"http://127.0.0.1:{binding.port}",
                                        trust_env=False, follow_redirects=False, timeout=5,
                                        transport=transport)
        self.lock = asyncio.Lock()
        self.session = None
        self.target = None
        self.cleanup = set()
        self.closed = False

    async def close(self):
        if self.closed:
            return
        self.closed = True
        with anyio.move_on_after(3, shield=True):
            try:
                if self.session:
                    await self.client.delete("/mcp", params={"channel": self.binding.channel},
                                             headers=self._headers())
            except httpx.HTTPError:
                pass
            finally:
                await self.client.aclose()

    def _headers(self):
        headers = {"Accept": "application/json, text/event-stream"}
        if self.session:
            headers.update({"Mcp-Session-Id": self.session, "MCP-Protocol-Version": PROTOCOL})
        return headers

    async def _rpc(self, method, params, key=None):
        headers = self._headers()
        if key:
            headers[PROFILE_KEY] = key
        body = {"jsonrpc": "2.0", "method": method, "params": params}
        if method != "notifications/initialized":
            body["id"] = uuid4().hex
        response = await self.client.post("/mcp", params={"channel": self.binding.channel}, headers=headers,
                                          json=body, timeout=185 if method == "tools/call" else 5)
        response.raise_for_status()
        if "id" not in body:
            return
        value = response.json()
        if value["jsonrpc"] != "2.0" or value["id"] != body["id"] or self.closed:
            raise ValueError("invalid upstream response")
        if "error" in value:
            raise ToolError("tool_unavailable")
        result = value["result"]
        if method == "initialize":
            if result["protocolVersion"] != PROTOCOL:
                raise ValueError("incompatible MCP version")
            self.session = response.headers["mcp-session-id"]
            if not self.session:
                raise ValueError("missing MCP session")
        return result

    def _availability(self, status):
        # The Go handler also checks its lease stamp atomically on dispatch.
        b = self.binding
        form, = status["instances"]
        instance = form["instance"]
        if not (status["success"] is True and status["channel"] == b.channel
                and status["database_id"] == b.database_id
                and status["registration"] in ("configured", "dynamic")
                and status["transport"] in ("file", "http")
                and str(UUID(instance)) == instance and UUID(instance).int):
            raise ValueError("unverified target")
        target = (status["transport"], instance)
        fresh = (form["fresh"] is True and status["session_count"] == 1
                 and status["presence"]["state"] == "fresh"
                 and status["current_transport"] == status["transport"])
        stale = (form["fresh"] is False and status["session_count"] == 0
                 and status["presence"]["state"] == "stale")
        if self.target is None and fresh:
            self.target = target
        if target != self.target or not (fresh or stale):
            raise ValueError("consumer changed")
        if stale:
            # At a breakpoint the polling form can stop renewing its lease.
            # Only permit cleanup already authorized on this Go MCP session.
            return self.cleanup | {"get_channel_status", "list_channels"}
        return None

    async def tools(self):
        try:
            async with self.lock:
                if self.closed:
                    raise ToolError("consumer_changed")
                if not self.session:
                    await self._rpc("initialize", {"protocolVersion": PROTOCOL, "capabilities": {},
                                                   "clientInfo": {"name": "Toolkit Python", "version": "1"}})
                    await self._rpc("notifications/initialized", {})
                response = await self.client.get("/1c/status", params={"channel": self.binding.channel})
                response.raise_for_status()
                status = response.json()
                limited = self._availability(status)
                catalog = await self._rpc("tools/list", {})
                if catalog.get("nextCursor"):
                    raise ValueError("incomplete tool catalog")
                visible = {}
                for entry in catalog["tools"]:
                    name = entry["name"]
                    if limited is not None:
                        if name not in limited:
                            continue
                    elif name.startswith("debug_") and (
                            status.get("debug_target_bound") is not True
                            or name.startswith("debug_measure_") and status.get("debug_profile_key_bound") is not True):
                        continue
                    if name in visible:
                        raise ValueError("duplicate tool")
                    visible[name] = Tool.model_validate(entry)
                if limited is None:
                    self.cleanup = CLEANUP.intersection(visible)
                return visible
        except (httpx.HTTPError, KeyError, ValueError, TypeError, AttributeError):
            await self.close()
            raise ToolError("consumer_changed: reconnect to a single registered GoProxy target") from None

    async def call(self, name, arguments, key):
        tools = await self.tools()
        if name not in tools or self.closed:
            raise ToolError("tool_unavailable")
        if name.startswith("debug_"):
            # FastMCP converts arguments before validation. Check the actual
            # public schema here, including when tools/list was skipped.
            validator = Draft202012Validator(tools[name].inputSchema, registry=Registry(),
                                              format_checker=Draft202012Validator.FORMAT_CHECKER)
            if not validator.is_valid(arguments):
                kind = "measurement" if name.startswith("debug_measure_") else "debug"
                raise ToolError(f"invalid {kind} command or arguments")
        try:
            raw = await self._rpc("tools/call", {"name": name, "arguments": arguments},
                                  key if name.startswith("debug_") else None)
            if name == "list_channels":
                # Never relay GoProxy's overview of other channels, even in text.
                row = raw["structuredContent"]["result"]
                if row["success"] is not True:
                    raise ToolError("tool_unavailable")
                selected = [c for group in row["groups"] if group["database_id"] == self.binding.database_id
                            for c in group["channels"] if c["name"] == self.binding.channel]
                public = {k: row[k] for k in ("success", "version", "proxy_version", "proxy_capabilities")}
                public.update(channel_count=len(selected), ungrouped=[], groups=[
                    {"database_id": self.binding.database_id, "channels": selected}] if selected else [])
                result = {"result": public}
                return CallToolResult(structuredContent=result,
                                      content=[TextContent(type="text", text=json.dumps(result))])
            return CallToolResult.model_validate(raw)
        except (httpx.HTTPError, KeyError, ValueError, TypeError, AttributeError):
            await self.close()
            raise ToolError("upstream_response_unknown: check the original operation before retrying") from None


class Gateway:
    def __init__(self):
        self.bindings = {}
        self.sessions = {}

    def reserved(self, channel):
        return any(name.lower() == channel.lower() for name in self.bindings)

    def authorize(self, scope, request, channel, session_id):
        """Called before the SDK can bind a session or receive its next message."""
        b = self.bindings.get(channel)
        if not b:
            return not self.reserved(channel)
        if (scope["path"] not in ("/mcp", "/mcp/message")
                or not scope.get("client") or scope["client"][0] != "127.0.0.1"
                or not scope.get("server") or scope["server"][0] != "127.0.0.1"
                or request.headers.getlist("host") not in ([f"127.0.0.1:{scope['server'][1]}"],
                                                            [f"localhost:{scope['server'][1]}"])
                or "origin" in request.headers or "forwarded" in request.headers
                or any(name.startswith("x-forwarded-") for name in request.headers)
                or not b.accepts(request.headers.getlist(PROFILE_KEY))
                or channel in consumer_registry.consumers):
            return False
        scope["go_debug"] = True
        if session_id:
            if channel_registry.get_channel(session_id) != channel:
                return False
            if session_id not in self.sessions:
                self.sessions[session_id] = Session(b)
            scope["go_session"] = self.sessions[session_id]
        return True

    async def close(self, session_id):
        active = self.sessions.pop(session_id, None)
        if active is not None:
            await active.close()

    async def shutdown(self):
        await asyncio.gather(*(self.close(sid) for sid in list(self.sessions)))


gateway = Gateway()


class DebugMCP(FastMCP):
    # A separate SDK tool cache keeps Go schemas out of ordinary Python sessions.
    def _session(self):
        request = self.get_context().request_context.request
        active = request.scope.get("go_session")
        if not active or not active.binding.accepts(request.headers.getlist(PROFILE_KEY)):
            raise ToolError("session unavailable")
        return active, request.headers[PROFILE_KEY]

    async def list_tools(self):
        active, _ = self._session()
        return list((await active.tools()).values())

    async def call_tool(self, name, arguments):
        active, key = self._session()
        return await active.call(name, arguments, key)
