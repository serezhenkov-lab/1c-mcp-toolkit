"""Local, opt-in task feedback for the Python MCP SDK. One new_task() per task.

    monitor = ValueClient(port)
    await monitor.login(password)
    task = monitor.new_task()
    async with task.session("qa", transport="http") as session:
        result = await session.call_tool("get_channel_status", {})
    # Only after a decision by the agent. Monitor writes are asynchronous.
    await task.feedback("qa", "get_channel_status", "helped")
    report = await monitor.summary(channel="qa")

Reuse the task across channels and sessions. A missing association is never
inferred from call order. Neither credentials nor the task key are persisted.
"""
import argparse
import asyncio
from contextlib import AsyncExitStack, asynccontextmanager
from datetime import date
from getpass import GetPassWarning, getpass
import json
import re
import secrets
import sys
import warnings

import httpx
from mcp import ClientSession
from mcp.client.sse import sse_client
from mcp.client.streamable_http import streamable_http_client


_TASK = "toolkit.local/task"
_NAME = re.compile(r"[A-Za-z0-9_-]{1,64}")


class MonitorError(RuntimeError):
    """Report HTTP status only. Do not propagate response bodies or headers."""

    def __init__(self, status=None):
        self.status = status
        super().__init__(f"Монитор вернул HTTP {status}." if status else "Нет корректного ответа монитора.")


class _TaskSession(ClientSession):
    def __init__(self, reader, writer, key):
        super().__init__(reader, writer)
        self._task_key = key

    async def call_tool(self, *args, meta=None, **kwargs):
        if meta is not None and _TASK in meta:
            raise ValueError("Метку задачи задаёт адаптер.")
        return await super().call_tool(*args, meta={**(meta or {}), _TASK: self._task_key}, **kwargs)


def _name(value):
    if not isinstance(value, str) or not _NAME.fullmatch(value):
        raise ValueError("Недопустимое имя проекта, канала или инструмента.")
    return value


def _project(value):
    return "~" if value == "~" else _name(value)


def _day(value):
    if not re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}", value):
        raise ValueError("Укажите дату в формате YYYY-MM-DD.")
    date.fromisoformat(value)
    return value


class ValueClient:
    """One loopback monitor. Login replaces its previous monitor session."""

    def __init__(self, port):
        if type(port) is not int or not 1 <= port <= 65535:
            raise ValueError("Недопустимый порт.")
        self._host = f"127.0.0.1:{port}"
        self._origin = "http://" + self._host
        self._token = None

    def new_task(self):
        return _Task(self)

    async def _post(self, path, payload):
        if path == "/ui/login":
            headers = {"Origin": self._origin, "Content-Type": "text/plain"}
            body = payload
        else:
            if not self._token:
                raise MonitorError(401)
            headers = {"Content-Type": "application/json", "Authorization": "Bearer " + self._token}
            body = json.dumps(payload).encode()
        headers["Host"] = self._host  # The monitor matches the port even when it is 80.
        try:
            # A fresh connection also isolates login cookies from both APIs.
            async with httpx.AsyncClient(trust_env=False, follow_redirects=False, timeout=10) as client:
                response = await client.post(self._origin + path, content=body, headers=headers)
            if response.status_code != 200:
                raise MonitorError(response.status_code)
            data = response.json()
            if not isinstance(data, dict):
                raise MonitorError()
            return data
        except (httpx.HTTPError, ValueError):
            raise MonitorError() from None

    async def login(self, password):
        self._token = None
        body = password.encode("utf-8")
        if not 1 <= len(body) <= 1024:
            raise ValueError("Длина пароля от 1 до 1024 байт UTF-8.")
        token = (await self._post("/ui/login", body)).get("token")
        if not isinstance(token, str) or not re.fullmatch(r"[A-Za-z0-9_-]+", token):
            raise MonitorError()
        self._token = token

    async def summary(self, *, from_day=None, to_day=None, channel=None, tool=None, project=None):
        """Select complete UTC days. The end date is exclusive."""
        payload = {k: _name(v) for k, v in (("channel", channel), ("tool", tool)) if v is not None}
        if project is not None:
            payload["project"] = _project(project)
        if from_day is not None:
            payload["from"] = _day(from_day)
        if to_day is not None:
            payload["to"] = _day(to_day)
        if from_day and to_day and from_day >= to_day:
            raise ValueError("Конец периода должен быть позже его начала.")
        result = await self._post("/ui/agent/summary", payload)
        if not isinstance(result.get("total"), dict) or not isinstance(result.get("tools"), dict):
            raise MonitorError()
        return result

    def _mcp_factory(self, channel, channel_token):
        origin = httpx.URL(self._origin)

        async def local_only(request):
            url = request.url
            if ((url.scheme, url.host, url.port) != (origin.scheme, origin.host, origin.port)
                    or url.userinfo or url.path not in ("/mcp", "/mcp/message")
                    or url.params.get_list("channel") not in ([], [channel])):
                raise ValueError("Недопустимый адрес MCP.")
            request.headers.pop("Cookie", None)
            request.headers.pop("Origin", None)
            if channel_token:
                request.headers["Authorization"] = "Bearer " + channel_token

        def http_client(**kwargs):
            # The SDK can follow redirects itself, even with follow_redirects off.
            return httpx.AsyncClient(trust_env=False, follow_redirects=False, max_redirects=0,
                                     event_hooks={"request": [local_only]}, **kwargs)

        return http_client

    @asynccontextmanager
    async def _session(self, channel, transport, channel_token, key=None):
        endpoint = self._origin + "/mcp?channel=" + _name(channel)
        http_client = self._mcp_factory(channel, channel_token)
        async with AsyncExitStack() as stack:
            if transport == "http":
                http = await stack.enter_async_context(http_client(timeout=httpx.Timeout(30, read=300)))
                connection = streamable_http_client(endpoint, http_client=http)
            elif transport == "sse":
                connection = sse_client(endpoint, httpx_client_factory=http_client)
            else:
                raise ValueError("Выберите транспорт http или sse.")
            streams = await stack.enter_async_context(connection)
            session = ClientSession(*streams[:2]) if key is None else _TaskSession(*streams[:2], key)
            await stack.enter_async_context(session)
            await session.initialize()
            yield session

    def session(self, channel, *, transport="http", channel_token=None):
        """An ordinary SDK session, without a task association."""
        return self._session(channel, transport, channel_token)


class _Task:
    def __init__(self, monitor):
        self._monitor = monitor
        self._key = secrets.token_hex(32)

    def session(self, channel, *, transport="http", channel_token=None):
        """Only the optional channel credential is sent to MCP."""
        return self._monitor._session(channel, transport, channel_token, self._key)

    async def feedback(self, channel, tool, rating):
        """Set or replace an explicit rating. No automatic retry on HTTP 404."""
        if rating not in ("helped", "missing", "workaround"):
            raise ValueError("Неизвестная оценка.")
        data = await self._monitor._post("/ui/agent/feedback", {
            "task": self._key, "channel": _name(channel), "tool": _name(tool), "rating": rating,
        })
        if data.get("accepted") is not True:
            raise MonitorError()


async def main():
    parser = argparse.ArgumentParser(description="Сводка GoProxy за дни UTC. Вход заменит предыдущий сеанс монитора.")
    parser.add_argument("--port", type=int, required=True)
    parser.add_argument("--from", dest="from_day", type=_day, metavar="YYYY-MM-DD")
    parser.add_argument("--to", dest="to_day", type=_day, metavar="YYYY-MM-DD", help="верхняя граница исключена")
    for name in ("channel", "tool"):
        parser.add_argument("--" + name, type=_name)
    parser.add_argument("--project", type=_project)
    args = vars(parser.parse_args())
    try:
        monitor = ValueClient(args.pop("port"))
        with warnings.catch_warnings():
            warnings.simplefilter("error", GetPassWarning)
            await monitor.login(getpass("Пароль монитора: "))
        print(json.dumps(await monitor.summary(**args), ensure_ascii=False, indent=2))
    except (EOFError, GetPassWarning, OSError):
        sys.exit("Нужен интерактивный терминал с защищённым вводом.")
    except (MonitorError, ValueError) as exc:
        sys.exit(str(exc))


if __name__ == "__main__":
    asyncio.run(main())
