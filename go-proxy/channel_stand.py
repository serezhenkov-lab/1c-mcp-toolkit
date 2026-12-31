"""Smoke test of the Windows release on two disposable file databases."""

import argparse
import asyncio
import hashlib
import json
import sqlite3
import zipfile
import os
import shutil
import socket
import subprocess
import tempfile
import time
from contextlib import ExitStack, closing, contextmanager
from datetime import datetime, timedelta, timezone
from pathlib import Path

import win32con
import win32gui
import win32process

from local_file_stand import CLIENT, FIXTURE, ROOT, checked_copy, start_proxy, stop
from verify import call, query

FIXTURE_HASH = "45b004dfb50c7f4c9ffcaa6d8ffab48d6230ca5fe26decf8564fc64625adb01a"


@contextmanager
def form(work, epf, key, channel, address, user="MVPTester", *, embedded_port=None, debug_proxy_port=None,
         visible=False, startup_dialogs=False):
    params = f"startup;channel={channel}"
    if embedded_port is not None:
        params += f";mode=embedded;port={embedded_port}"
        if debug_proxy_port is not None:
            params += f";debug_proxy_port={debug_proxy_port}"
    elif address:
        params += f";mode=proxy;url={address}"
    startup = subprocess.STARTUPINFO()
    startup.dwFlags |= subprocess.STARTF_USESHOWWINDOW
    startup.wShowWindow = win32con.SW_SHOWNORMAL if visible else subprocess.SW_HIDE
    child = subprocess.Popen([
        CLIENT, "ENTERPRISE", "/F", work / key, "/N", user, "/Execute", epf,
        "/C", params, *([] if startup_dialogs else ["/DisableStartupDialogs"]), "/DisableStartupMessages",
        "/Out", work / (channel + user + key + ".log"),
    ], cwd=work, startupinfo=startup)
    try:
        yield child
        def close_window(hwnd, _):
            if (win32process.GetWindowThreadProcessId(hwnd)[1] == child.pid
                    and win32gui.GetClassName(hwnd).startswith("V8TopLevelFrame")):
                win32gui.PostMessage(hwnd, win32con.WM_CLOSE, 0, 0)
        win32gui.EnumWindows(close_window, None)
        child.wait(timeout=25)
    finally:
        stop(child)


async def verify_form(child, url, name, expected):
    deadline = time.monotonic() + 65
    while child.poll() is None and time.monotonic() < deadline:
        state = await call(url + "?channel=" + name, "get_channel_status")
        transport = state.get("transport")
        if (state.get("database_id") and state.get("session_count") == 1
                and transport in ("http", "file") and (expected is None or transport == expected)):
            await asyncio.sleep(2)
            await query(url, name)
            if expected is None:
                print("Auto selected", transport, flush=True)
            return state["database_id"]
        await asyncio.sleep(1)
    raise RuntimeError(f"Registration timed out for {name} via {expected}")


def switch_probe(work, http, builder):
    """Build a disposable timer-driven copy. Never write to the shipped EPF."""
    src = work / "fixture"
    shutil.copytree(ROOT / "1c" / "MCPToolkit", src)
    module = src / "MCPToolkit/Forms/Форма/Ext/Form/Module.bsl"
    opening = "Процедура ПриОткрытии(Отказ)"
    text = module.read_text(encoding="utf-8-sig")
    assert text.count(opening) == 1
    text = text.replace(opening, opening + '\n    ПодключитьОбработчикОжидания("ПробаПереключения", 1);')
    refusal = "Процедура ОтказРегистрацииКанала(Ответ, Причина)"
    assert text.count(refusal) == 1
    text = text.replace(refusal, refusal + f"""
    ДанныеОтказа = ПолучитьДвоичныеДанныеИзСтроки(Причина, КодировкаТекста.UTF8);
    ДанныеОтказа.Записать("{work / 'reason'}");""")
    text += f"""
&НаКлиенте
Процедура ПробаПереключения() Экспорт
    Сигнал = Новый Файл("{work / 'switch'}");
    Если Не Сигнал.Существует() Тогда Возврат; КонецЕсли;
    ПробаОтмены = Новый Файл("{work / 'cancel'}");
    Если ПробаОтмены.Существует() Тогда
        Если ЗавершениеКанала <> Неопределено Тогда Возврат; КонецЕсли;
        ОтключитьОбработчикОжидания("ПробаПереключения");
        Подключиться(Неопределено, Ложь);
        Возврат;
    КонецЕсли;
    Отключиться(Неопределено);
    Если ЗавершениеКанала = Неопределено Тогда
        ВызватьИсключение "Форма не ожидает подтверждения";
    КонецЕсли;
    ВариантПодключения = 0;
    АдресСервера = "{http}";
    Подключиться(Неопределено, Ложь);
    Если ЗавершениеКанала.Повтор = Неопределено Тогда
        ВызватьИсключение "Выбор не отложен";
    КонецЕсли;
    Отключиться(Неопределено);
    Если ЗавершениеКанала.Повтор <> Неопределено Тогда
        ВызватьИсключение "Выбор не отменён";
    КонецЕсли;
    ДанныеОтмены = ПолучитьДвоичныеДанныеИзСтроки("cancel", КодировкаТекста.UTF8);
    ДанныеОтмены.Записать("{work / 'cancel'}");
КонецПроцедуры
"""
    module.write_text(text, encoding="utf-8-sig")
    probe = work / "switch.epf"
    subprocess.run([builder, "DESIGNER", "/F", work / "qa1", "/N", "MVPTester",
                    "/DisableStartupDialogs", "/DisableStartupMessages",
                    "/LoadExternalDataProcessorOrReportFromFiles", src / "MCPToolkit.xml", probe,
                    "/Out", work / "build.log"], check=True)
    return probe


async def rollback(work, cfg, http, old, exe):
    # Keep both journal generations. No writes outside the generated work tree.
    if hashlib.sha256(old.read_bytes()).hexdigest() != FIXTURE_RELEASE:
        raise ValueError("Expected the verified 26.D22.Q21 package")
    with zipfile.ZipFile(old) as archive:
        previous = Path(archive.extract("PC/toolkit-proxy.exe", work))
        legacy = Path(archive.extract("Terminal/MCPToolkit__26_D22_Q21.epf", work))

    def bindings():
        with closing(sqlite3.connect((work / "journal/operations.sqlite3").as_uri()+"?mode=ro", uri=True)) as db:
            return db.execute("SELECT name,database_id,file,dynamic FROM channel_binding ORDER BY name").fetchall()

    endpoint = http + "/mcp"
    for phase, binary in [("baseline", previous), ("upgrade", exe), ("rollback", previous)]:
        with ExitStack() as stack:
            proxy = start_proxy(work, cfg, binary, False)
            stack.callback(stop, proxy)
            await asyncio.sleep(2)
            if proxy.poll() is not None:
                raise RuntimeError("Proxy failed to start in " + phase)
            if phase == "upgrade":
                assert bindings() == before
                for name, dbid, _, _ in before:
                    # Status is local. No new command may precede the rollback.
                    status = await call(endpoint + "?channel=" + name, "get_channel_status")
                    assert not status.get("can_dispatch") and not status.get("session_count")
            else:
                for key, channel in [("qa1", "alpha"), ("qa2", "beta")]:
                    with form(work, legacy, key, channel, http) as child:
                        await verify_form(child, endpoint, channel, "http")
        if phase == "baseline":
            before = bindings()
            assert len(before) == 2 and before[0][1] != before[1][1]
            for part in ("journal", "exchange"):
                shutil.copytree(work / part, work / ("saved-" + part))
            saved = cfg.read_bytes()
        elif phase == "upgrade":
            assert cfg.read_bytes() == saved
            for part in ("journal", "exchange"):
                (work / part).rename(work / ("upgraded-" + part))
                shutil.copytree(work / ("saved-" + part), work / part)
        else:
            assert bindings() == before
        print(phase, "OK", flush=True)


FIXTURE_RELEASE = "ec015895d3af162423d32c6f8b3104fb52fe3b1e9a6b12249545f5f581881376"


async def identity_probe(work, proxy, epf, endpoint, http, cfg, exe):
    # Race two first connections without seeding a GUID in the fixture.
    with form(work, epf, "qa1", "alpha", http) as a, form(work, epf, "qa1", "gamma", http, "MVPSecond") as b:
        ids = await asyncio.gather(verify_form(a, endpoint, "alpha", "http"),
                                   verify_form(b, endpoint, "gamma", "http"))
        assert ids[0] == ids[1]
    journal = work / "journal/operations.sqlite3"
    with closing(sqlite3.connect(journal.as_uri()+"?mode=ro", uri=True)) as db:
        assert db.execute("SELECT database_id,source,generation FROM database_home").fetchall() == [(ids[0],"own",1)]
    # Neither the original client nor a live lease is available to block the copy.
    shutil.copytree(work/"qa1", work/"clone")
    folder = work/"exchange"/".registration"
    with form(work, epf, "clone", "alpha", "file://"+str(work/"exchange")) as clone:
        for _ in range(100):
            assert clone.poll() is None and proxy.poll() is None
            if any(json.loads(f.read_text(encoding="utf-8-sig")).get("error") == "database_location_conflict"
                   for f in folder.glob("*.reply.json")):
                break
            await asyncio.sleep(.5)
        else:
            raise RuntimeError("No explicit refusal for the restored copy")
    with form(work, epf, "qa1", "alpha", "file://"+str(work/"exchange")) as original:
        assert await verify_form(original, endpoint, "alpha", "file") == ids[0]
    print("Concurrent initialization, denied clone and return to original OK", flush=True)
    stop(proxy)
    # Only the owner can provision this permission, outside the database.
    def location(folder):
        fields = ["v1", "local", socket.gethostname().lower(), str(work / folder).lower()]
        return hashlib.sha256(json.dumps(fields, ensure_ascii=False, separators=(",", ":")).encode()).hexdigest()

    (work / "qa1").rename(work / "moved")
    settings = json.loads(cfg.read_text())
    settings["database_move"] = {
        "database_id": ids[0], "generation": 1,
        "from": location("qa1"), "to": location("moved"),
        "expires": (datetime.now(timezone.utc) + timedelta(minutes=5)).isoformat(),
    }
    cfg.write_text(json.dumps(settings))
    restarted = start_proxy(work, cfg, exe, False)
    try:
        await asyncio.sleep(2)
        assert restarted.poll() is None
        with form(work, epf, "moved", "alpha", http) as a, form(work, epf, "moved", "gamma", http, "MVPSecond") as b:
            assert await verify_form(a, endpoint, "alpha", "http") == ids[0]
            assert await verify_form(b, endpoint, "gamma", "http") == ids[0]
        with closing(sqlite3.connect(journal.as_uri()+"?mode=ro", uri=True)) as db:
            assert db.execute("SELECT location_id,generation FROM database_home").fetchall() == [(location("moved"),2)]
        print("Authorized move of two channels OK", flush=True)
    finally:
        stop(restarted)


async def run(exe, epf, builder=None, old=None, peers=False, identity=False):
    work = Path(tempfile.mkdtemp(dir=ROOT / ".local", prefix="channel-stand-"))
    print(work.name, flush=True)
    for key in ("qa1", "qa2"):
        (work / key).mkdir()
        checked_copy(FIXTURE, work / key / "1Cv8.1CD", FIXTURE_HASH)
    subprocess.run(["pwsh", "-NoProfile", "-File", Path(__file__).with_name("channel_preflight.ps1"),
                    "-Stand", work, *(["-SecondUser"] if peers or identity else [])], check=True)
    os.environ["LOCALAPPDATA"] = str(work)
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    http = f"http://127.0.0.1:{port}"
    files = "file://" + str(work / "exchange")
    cfg = work / "config.json"
    cfg.write_text(json.dumps(dict(port=port, channels=[], auto_register=True)))
    if old:
        return await rollback(work, cfg, http, old, exe)
    if builder:
        probe = switch_probe(work, http, builder)
    with ExitStack() as stack:
        proxy = start_proxy(work, cfg, exe, False)
        stack.callback(stop, proxy)
        await asyncio.sleep(2)
        if proxy.poll() is not None:
            raise RuntimeError("Isolated proxy failed to start")
        endpoint = http + "/mcp"
        if identity:
            return await identity_probe(work, proxy, epf, endpoint, http, cfg, exe)
        beta = stack.enter_context(form(work, epf, "qa2", "beta", http))
        second = await verify_form(beta, endpoint, "beta", "http")
        if peers:
            with form(work, epf, "qa1", "alpha", http) as alpha:
                first = await verify_form(alpha, endpoint, "alpha", "http")
                assert first != second
                with form(work, epf, "qa1", "gamma", http, "MVPSecond") as gamma:
                    assert await verify_form(gamma, endpoint, "gamma", "http") == first
                    assert await verify_form(alpha, endpoint, "alpha", "http") == first
                with form(work, epf, "qa1", "alpha", http, "MVPSecond") as duplicate:
                    for _ in range(55):
                        assert duplicate.poll() is None
                        state = await call(endpoint + "?channel=alpha", "get_channel_status")
                        if state.get("session_count") == 2:
                            assert "duplicate_instances" in state["warnings"]
                            break
                        await asyncio.sleep(1)
                    else:
                        raise RuntimeError("Missing second form")
                assert await verify_form(alpha, endpoint, "alpha", "http") == first
                assert await verify_form(beta, endpoint, "beta", "http") == second
                print("two users and duplicate form OK", flush=True)
            return
        if builder:
            with form(work, probe, "qa1", "alpha", files) as alpha:
                first = await verify_form(alpha, endpoint, "alpha", "file")
                assert first != second
                with form(work, probe, "qa2", "alpha", http) as foreign:
                    for _ in range(65):
                        assert foreign.poll() is None
                        if (work / "reason").is_file():
                            break
                        await asyncio.sleep(1)
                    assert (work / "reason").read_text(encoding="utf-8-sig") == "channel_conflict"
                    assert await verify_form(alpha, endpoint, "alpha", "file") == first
                print("foreign database rejected OK", flush=True)
                (work / "switch").touch()
                assert await verify_form(alpha, endpoint, "alpha", "http") == first
                assert await verify_form(beta, endpoint, "beta", "http") == second
                assert (work / "cancel").is_file()
                print("single form cancellation then HTTP OK", flush=True)
            return
        first = None
        # A recent file probe takes priority over the saved loopback address.
        for address, expected in [
            (http, "http"), (None, "http"), (files, "file"),
            (files, "file"), (None, "file"), (http, "http"),
        ]:
            with form(work, epf, "qa1", "alpha", address) as alpha:
                current = await verify_form(alpha, endpoint, "alpha", expected)
                assert current != second and (first is None or first == current)
                first = current
                assert await verify_form(beta, endpoint, "beta", "http") == second
                print("auto" if not address else "explicit", expected, "OK", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("proxy", type=Path)
    parser.add_argument("epf", type=Path)
    parser.add_argument("--switch-builder", type=Path)
    parser.add_argument("--rollback-from", type=Path)
    parser.add_argument("--peers", action="store_true")
    parser.add_argument("--identity", action="store_true")
    args = parser.parse_args()
    asyncio.run(asyncio.wait_for(run(args.proxy.resolve(), args.epf.resolve(), args.switch_builder, args.rollback_from, args.peers, args.identity), 520))
