"""HTTP -> file -> HTTP on one disposable DebugMcpPilot session.

Only the separate test EPF has a timer emulating changes of connection.
The installed components and production source tree remain untouched.
"""
import argparse
import asyncio
from contextlib import ExitStack, closing
import hashlib
import json
import os
from pathlib import Path
import secrets
import shutil
import socket
import sqlite3
import subprocess
import tempfile
import time

import httpx

from http_debug_stand import (
    CHANNEL, CLIENT, HOST, LOCAL, ROOT, STANDS, close_client, discover,
    free_port, owned_listener, prepare, ready, session, stop,
)
from profile_runtime import CLIENT as MODULE, SERVER, call, check_identity


def build_probe(work, db, env, http):
    source = work / 'source'
    shutil.copytree(ROOT / '1c/MCPToolkit', source)
    module = source / 'MCPToolkit/Forms/Форма/Ext/Form/Module.bsl'
    opening = 'Процедура ПриОткрытии(Отказ)'
    code = module.read_text(encoding='utf-8-sig')
    assert code.count(opening) == 1
    code = code.replace(opening, opening +
                        '\n\tПодключитьОбработчикОжидания("ПробаМаршрутаЗамера", 1);')
    code += f"""
&НаКлиенте
Процедура ПробаМаршрутаЗамера() Экспорт
    ПовторHTTP = Новый Файл("{work / 'resume-http'}");
    Если ПовторHTTP.Существует() Тогда
        Если Не ФлагПодключения И ЗавершениеКанала = Неопределено Тогда
            ОтключитьОбработчикОжидания("ПробаМаршрутаЗамера");
            Подключиться(Неопределено, Ложь);
        КонецЕсли;
        Возврат;
    КонецЕсли;
    Если Не ФлагПодключения Или ЗавершениеКанала <> Неопределено
        Или ОжидающийОтветHTTP <> Неопределено Тогда Возврат; КонецЕсли;
    Если КаталогиФайловыхЗаданий <> Неопределено И КаталогиФайловыхЗаданий.Количество() > 0 Тогда
        Возврат;
    КонецЕсли;
    НаФайл = Новый Файл("{work / 'to-file'}");
    Обратно = Новый Файл("{work / 'to-http'}");
    ВторойФайл = Новый Файл("{work / 'again-file'}");
    ВторойHTTP = Новый Файл("{work / 'again-http'}");
    Пауза = Новый Файл("{work / 'pause-http'}");
    Если Пауза.Существует() Тогда
        Отключиться(Неопределено);
        Возврат;
    ИначеЕсли ВторойHTTP.Существует() Или (Обратно.Существует() И Не ВторойФайл.Существует()) Тогда
        Если ВариантПодключения <> 2 Тогда Возврат; КонецЕсли;
        Отключиться(Неопределено);
        АдресСервера = "{http}";
    ИначеЕсли НаФайл.Существует() И ВариантПодключения = 0 Тогда
        Отключиться(Неопределено);
        АдресСервера = "file://{work / 'exchange'}";
    Иначе
        Возврат;
    КонецЕсли;
    ОбновитьПредставлениеРежимаПодключения();
    Подключиться(Неопределено, Ложь);
КонецПроцедуры
"""
    module.write_text(code, encoding='utf-8-sig')
    epf = work / 'handoff.epf'
    subprocess.run([CLIENT.parent / '1cv8.exe', 'DESIGNER', '/F', db, '/N', 'ToolkitTester',
                    '/DisableStartupDialogs', '/DisableStartupMessages',
                    '/LoadExternalDataProcessorOrReportFromFiles', source / 'MCPToolkit.xml', epf,
                    '/Out', work / 'build.log'], cwd=work, env=env, check=True, timeout=100,
                   creationflags=subprocess.CREATE_NO_WINDOW)
    assert epf.stat().st_size > 0
    print('Disposable timer EPF', hashlib.sha256(epf.read_bytes()).hexdigest()[:12], flush=True)
    return epf


async def exercise(work, http, database, children, restart=None):
    url = f'{http}/mcp?channel={CHANNEL}'
    auth = {'X-Toolkit-Profile-Key': secrets.token_hex(32)}

    async def wait(route):
        async with httpx.AsyncClient(trust_env=False) as client:
            end = time.monotonic() + 50
            while time.monotonic() < end:
                if any(c.poll() is not None for c in children):
                    raise RuntimeError('A test process exited')
                status = (await client.get(f'{http}/1c/status?channel={CHANNEL}')).json()
                if route is None and status.get('database_id') == database and (
                        not status.get('debug_target_bound') and status.get('current_transport') is None):
                    print('Verified release', flush=True)
                    return
                if (status.get('database_id') == database and status.get('session_count') == 1
                        and status.get('current_transport') == route and status.get('debug_target_bound')
                        and status.get('debug_profile_key_bound')):
                    print('Verified registration', route, flush=True)
                    return
                await asyncio.sleep(.4)
        raise TimeoutError(f'No fresh {route} registration')

    async def pilot(reader):
        out = await call(reader, 'execute_code', execution_context='client',
                         code='Результат = PilotClient.ПроверитьСервер();')
        assert out['success'] and out['data'] == 'PILOT-CLIENT:42/TEST-SERVER:2/TEST-SERVER:4/TEST-SERVER:6'

    await wait('http')
    async with session(url, auth) as first:
        await check_identity(first)
        await call(first, 'debug_attach')
        start = await call(first, 'debug_measure_start', include_server=True,
                           scenario='Same client handoff', timeout_seconds=180)
        assert start['recoverable']
        ref = dict(measurement_id=start['measurement_id'])
        print('Started joint profile', flush=True)
    for route in ('file', 'http'):
        (work / f'to-{route}').touch()
        await wait(route)
        async with session(url, auth, sse=route == 'file') as owner, session(url) as reader:
            status = await call(owner, 'debug_status')
            assert status['available'] and status.get('profiles_available') is not False, status.get('reason')
            recovered = await call(owner, 'debug_measure_recover', **ref)
            assert recovered['measurement_id'] == ref['measurement_id']
            assert (await reader.call_tool('debug_measure_stop', ref)).isError
            assert (await call(owner, 'debug_measure_results', **ref))['active']
            await call(owner, 'debug_measure_extend', **ref, timeout_seconds=20)
            await pilot(reader)
            print('Recovered, extended and ran PilotClient via', route, flush=True)
            if route == 'http':
                page = await call(owner, 'debug_measure_stop', **ref)
                assert page['all_targets_received'] and not page['partial'], page.get('warning')
                assert {t['target_type'] for t in page['targets']} == {'ManagedClient', 'ServerEmulation'}
                again = await call(owner, 'debug_measure_stop', **ref)
                assert again['total_rows'] == page['total_rows']
                await call(owner, 'debug_measure_clear', **ref)
                await call(owner, 'debug_detach')
                saved = await call(owner, 'debug_measure_results', **ref)
                assert saved['total_rows'] == page['total_rows']
                client = await call(owner, 'debug_measure_results', **ref, object_id=MODULE, server_calls_only=True)
                assert [(r['line'], r['count']) for r in client['rows']] == [(18, 6)]
                server = await call(owner, 'debug_measure_results', **ref, object_id=SERVER, target_type='ServerEmulation')
                assert any(r['line'] == 7 and r['count'] == 6 for r in server['rows'])
                await call(owner, 'debug_measure_pin', **ref, pinned=True)
                print('Both targets received. Repeated stop and saved rows:', page['total_rows'], flush=True)
    if restart is not None:
        # This measurement starts on the actual file relay. Let the original
        # deadline expire after recovery with the HTTP registration.
        (work / 'again-file').touch()
        await wait('file')
        async with session(url, auth) as owner, session(url) as reader:
            await call(owner, 'debug_attach')
            start = await call(owner, 'debug_measure_start', include_server=True,
                               scenario='Same client handoff', timeout_seconds=45)
            timed = dict(measurement_id=start['measurement_id'])
            assert start['recoverable'] and timed != ref
            await pilot(reader)
            print('Second joint profile started on the file relay', flush=True)
        (work / 'again-http').touch()
        await wait('http')
        async with session(url, auth, sse=True) as owner:
            recovered = await call(owner, 'debug_measure_recover', **timed)
            assert recovered['deadline'] == start['profile']['deadline']
            print('Original file deadline preserved on HTTP', flush=True)
        async with session(url, auth) as history:
            end = time.monotonic() + 70
            while time.monotonic() < end:
                entries = (await call(history, 'debug_measure_list'))['items']
                if len(entries) == 2:
                    break
                await asyncio.sleep(1)
            else:
                raise TimeoutError('No timeout profile after file recovery')
            assert entries[0]['measurement_id'] == timed['measurement_id']
            assert entries[0]['reason'] == 'timeout' and not entries[0]['partial']
            second = await call(history, 'debug_measure_results', **timed, object_id=MODULE, server_calls_only=True)
            assert [(r['line'], r['count']) for r in second['rows']] == [(18, 3)]
            assert second['all_targets_received'] and not second['partial']
            print('Timeout after recovery received both targets and three pilot calls', flush=True)
        (work / 'pause-http').touch()
        await wait(None)
        children[0] = await restart()
        (work / 'resume-http').touch()
        await wait('http')
        other = {'X-Toolkit-Profile-Key': secrets.token_hex(32)}
        async with session(url, auth, sse=True) as owner, session(url, other) as reader:
            items = (await call(owner, 'debug_measure_list'))['items']
            assert len(items) == 2 and items[1]['pinned'] and items[1]['measurement_id'] == ref['measurement_id']
            assert not items[0]['pinned'] and items[0]['measurement_id'] == timed['measurement_id']
            restored = await call(owner, 'debug_measure_results', **ref, object_id=MODULE, server_calls_only=True)
            assert restored['rows'] == client['rows'] and restored['targets'] == client['targets']
            diff = await call(owner, 'debug_measure_compare', before_id=ref['measurement_id'],
                              after_id=timed['measurement_id'])
            assert diff['matched'] and not diff['partial'] and diff['before']['pinned']
            assert not (await call(reader, 'debug_measure_list'))['items']
            assert (await reader.call_tool('debug_measure_results', ref)).isError
            assert (await reader.call_tool('debug_measure_delete', timed)).isError
            await call(owner, 'debug_measure_delete', **timed)
            assert (await owner.call_tool('debug_measure_results', timed)).isError
            await call(owner, 'debug_measure_pin', **ref, pinned=False)
            print('Restart: comparison, pin, deletion and owner isolation passed', flush=True)
    with closing(sqlite3.connect((work / 'journal/measurements.sqlite3').as_uri() + '?mode=ro', uri=True)) as db:
        assert db.execute('SELECT id FROM measurements WHERE finished IS NOT NULL').fetchall() == [(ref['measurement_id'],)]
    with closing(sqlite3.connect((work / 'journal/operations.sqlite3').as_uri() + '?mode=ro', uri=True)) as db:
        expected = 2 if restart is not None else 1
        assert db.execute("SELECT COUNT(*) FROM file_dispatch WHERE tool='_debug_file_bind'").fetchone() == (expected,)


async def run(exe):
    if not __debug__ or STANDS.resolve(strict=True) != STANDS:
        raise ValueError('Expected the disposable fixture directory with assertions enabled')
    exe = exe.resolve(strict=True)
    if not exe.is_file() or exe.suffix.lower() != '.exe' or not exe.is_relative_to(LOCAL):
        raise ValueError('Expected a local test build under .local')
    work = Path(tempfile.mkdtemp(prefix='http-', dir=STANDS))
    print('Stand', work.name, 'proxy', hashlib.sha256(exe.read_bytes()).hexdigest()[:12], flush=True)
    env = dict(os.environ, LOCALAPPDATA=str(work), NO_PROXY='127.0.0.1,localhost')
    os.environ['NO_PROXY'] = env['NO_PROXY']
    db, database = prepare(work, env)
    with ExitStack() as stack:
        def spawn(name, command, *, thin=False):
            log = stack.enter_context((work / (name + '.log')).open('wb'))
            startup = subprocess.STARTUPINFO()
            startup.dwFlags |= subprocess.STARTF_USESHOWWINDOW
            startup.wShowWindow = subprocess.SW_HIDE
            child = subprocess.Popen(command, cwd=work, env=env, stdout=log, stderr=log,
                                     creationflags=0 if thin else subprocess.CREATE_NO_WINDOW,
                                     startupinfo=startup)
            stack.callback(close_client if thin else stop, child)
            return child

        debug = free_port()
        dbgs = spawn('dbgs', [CLIENT.parent / 'dbgs.exe', '--addr=' + HOST, f'--port={debug}'])
        await ready(debug, dbgs)
        owned_listener(debug, dbgs)
        exchange = work / 'exchange'
        exchange.mkdir()
        with socket.socket() as reserve:
            reserve.setsockopt(socket.SOL_SOCKET, socket.SO_EXCLUSIVEADDRUSE, 1)
            reserve.bind((HOST, 0))
            go = reserve.getsockname()[1]
            http = f'http://{HOST}:{go}'
            epf = build_probe(work, db, env, http)
            thin = spawn('thin', [
                CLIENT, 'ENTERPRISE', '/F', db, '/N', 'ToolkitTester', '/DEBUG', '-http', '-attach',
                '/DEBUGGERURL', f'http://{HOST}:{debug}', '/Execute', epf, '/C',
                f'startup;mode=proxy;url={http};channel={CHANNEL};debug_dbgs_port={debug}',
                '/DisableStartupDialogs', '/DisableStartupMessages', '/Out', work / 'client.log',
            ], thin=True)
            base = await discover(debug, dbgs, thin)
            cfg = work / 'config.json'
            cfg.write_text(json.dumps({
                'port': go, 'channels': [], 'auto_register': True, 'require_identity_v2': True,
                'monitor': {'enabled': False}, 'debug_file_channels': [CHANNEL],
                'debug_file_endpoints': {CHANNEL: f'http://{HOST}:{debug}'},
                'debug_http_channels': {CHANNEL: {'port': debug, 'database_id': database,
                                                   'infobase_id': base, 'share_file_profiles': True}},
            }), encoding='utf-8')
        command = [exe, '-config', cfg, '-journal-copy', work / 'journal/operations.sqlite3',
                   '-exchange', exchange, '-debug-file']
        proxy = spawn('proxy', command)
        await ready(go, proxy)
        owned_listener(go, proxy)

        async def restart():
            stop(proxy)
            after = spawn('proxy-after', command)
            await ready(go, after)
            owned_listener(go, after)
            assert after.pid != proxy.pid
            return after

        await exercise(work, http, database, [proxy, dbgs, thin], restart)
    print('PASS HTTP -> file -> HTTP', flush=True)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--exe', type=Path, required=True)
    asyncio.run(run(parser.parse_args().exe))
