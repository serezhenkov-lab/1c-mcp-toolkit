"""Compare actual form rows with the isolated monitor on a DebugMcpPilot copy."""
import argparse
import asyncio
import json
import os
import secrets
import socket
import subprocess
import sys
import tempfile
import time
import uuid
from contextlib import ExitStack
from pathlib import Path

import httpx

ROOT = Path(__file__).resolve().parents[2]
sys.path[:0] = [str(ROOT / 'go-proxy'), str(ROOT / 'tests')]
from http_debug_stand import (CHANNEL, CLIENT, HOST, LOCAL, STANDS, close_client, discover,
                              free_port, owned_listener, prepare, ready, stop)
from profile_runtime import CLIENT as MODULE, call, check_identity, session
from profile_history_runtime import check as history

# Execute in the client module itself. Read only the fields displayed in the
# journal. The verification call and other application commands are excluded.
READ = """
Если Не Подключено Или (СокрЛП(Статус) <> "Подключено" И СокрЛП(Статус) <> "Подключено через RDP"
    И Лев(Статус, 14) <> "Сервер запущен") Тогда
    ВызватьИсключение "Состояние канала изменилось после команды отладки " + Строка(Подключено) + " " + Лев(Статус, 32);
КонецЕсли;
Результат = Новый Массив;
Для Каждого Запись136 Из ЖурналВызовов Цикл
    Д136 = ПодробностиЖурнала.Получить(Запись136.ПолучитьИдентификатор());
    Если Д136 <> Неопределено И (Лев(Д136.Название, 6) = "debug_" Или Д136.Название = "_debug_file_bind") Тогда
        Результат.Добавить(Новый Структура("id,tool,status,ms,started", Д136.Ид, Д136.Название,
            СокрЛП(Д136.Статус), Д136.Длительность, Д136.Начало));
    КонецЕсли;
КонецЦикла;
Результат = ЗаписатьJSON2(Результат);
"""


async def snapshot(client):
    r = await call(client, 'execute_code', execution_context='client', code=READ)
    if not r.get('success'):
        raise ValueError(str(r.get('error'))[:350])
    rows = r['data']
    for _ in range(2):
        if isinstance(rows, str):
            rows = json.loads(rows)
    assert isinstance(rows, list)
    return rows


async def replay(client):
    # Only on the disposable fixture, after comparing and saving the real rows.
    stream = str(uuid.uuid4())
    ids = [str(uuid.uuid4()) for _ in range(7)]
    start = int(time.time() - 600) * 1000
    def event(i, seq, outcome=None, reason=''):
        return dict(id=ids[i], seq=seq, start_seq=seq - int(bool(outcome)),
                    tool='debug_get_variables', started_ms=start, execution_ms=i,
                    phase='finish' if outcome else 'start', outcome=outcome or 'active',
                    reason=reason, monitor=False)

    def deliver(*events):
        raw = json.dumps(dict(stream=stream, events=events, dropped=1)).replace('"', '""')
        return f'ПринятьЖурналОтладки(ПрочитатьJSON2("{raw}"), К136);\n'

    # Lost start, lost ACK of a batch, explicit clear, then a late finish
    # that must not resurrect a cleared row, even after an earlier overflow.
    first = deliver(event(0, 2, 'success'), event(1, 3))
    tail = [event(1, 4, 'success')]
    for i, result in enumerate(['denied', 'error', 'error', 'cancelled', 'unknown'], 2):
        tail.extend([event(i, 2*i+1), event(i, 2*i+2, result, 'timeout' if i == 4 else '')])
    code = 'К136 = ПодключениеКанала.ЖурналОтладки; ОчиститьЖурнал(Неопределено);\n'
    code += first * 2
    code += """
Если ЖурналВызовов.Количество() <> 4 Или К136.Номер <> 3 Или К136.Пропуски <> 1 Тогда
    ВызватьИсключение "Повтор, пропуск или отсутствие монитора";
КонецЕсли;
ОчиститьЖурнал(Неопределено);
"""
    code += first + deliver(*tail) * 2 + 'Результат = К136.Номер;'
    result = await call(client, 'execute_code', execution_context='client', code=code)
    assert result.get('success') and int(result['data']) == 14, str(result.get('error'))[:400]
    rows = await snapshot(client)
    assert len(rows) == 5 and {r['id'] for r in rows} == set(ids[2:]), rows
    states = ['Отказ', 'Ошибка', 'Таймаут', 'Отменено', 'Исход неизвестен']
    for r in rows:
        i = ids.index(r['id'])
        assert (r['status'], r['ms']) == (states[i-2], str(i)+' мс')
    print('Lost start, duplicate ACK, clear, late finish and five outcomes passed', flush=True)


def log(address):
    with httpx.Client(trust_env=False, base_url=address) as http:
        rows = []
        for i in range(20):
            page = http.get('/ui/log', params={'page': i}).raise_for_status().json()
            assert not page['gap']
            rows.extend(page['calls'] or [])
            if len(rows) == page['count']:
                break
        assert len(rows) == page['count']
        return [r for r in rows if r['Tool'].startswith('debug_')]


async def compare(client, address, work):
    await asyncio.sleep(1.5)
    expected = log(address)
    assert expected and all(not r['Job'] and not r['Operation'] for r in expected)
    for _ in range(16):
        rows = await snapshot(client)
        if len(rows) == len(expected) and all(r['status'] != 'Выполняется' for r in rows):
            break
        await asyncio.sleep(1)
    print('Form', len(rows), 'monitor', len(expected), 'unique', len({r['id'] for r in rows}), flush=True)
    assert len({r['id'] for r in rows}) == len(rows) == len(expected)
    by_id = {r['id']: r for r in rows}
    states = dict(success='Выполнено', denied='Отказ', cancelled='Отменено', error='Ошибка', unknown='Исход неизвестен')
    from datetime import datetime
    for r in expected:
        actual = by_id[r['ID']]
        status = 'Таймаут' if r['Reason'] == 'timeout' else states[r['Outcome']]
        start = datetime.fromisoformat(r['Start']).astimezone().strftime('%d.%m.%Y %H:%M:%S')
        assert (actual['tool'], actual['status'], actual['ms'], actual['started']) == (
            r['Tool'], status, str(r['Duration']) + ' мс', start), (actual, status, r['Duration'], start)
    (work / 'pairs.json').write_text(json.dumps(rows, ensure_ascii=False), encoding='utf-8')
    print('Matched', len(rows), 'calls,', len({r['Tool'] for r in expected}), 'tools', rows[0], flush=True)


async def breakpoint(url, debug, address, sse):
    async with session(url) as runner, session(debug, sse=sse) as owner:
        await check_identity(runner)
        await call(owner, 'debug_attach')
        try:
            await call(owner, 'debug_set_breakpoint', object_id=MODULE, line=18)
            task = asyncio.create_task(call(runner, 'execute_code', execution_context='client',
                                            code='Результат = PilotClient.ПроверитьСервер();'))
            try:
                assert (await call(owner, 'debug_wait_for_stop'))['configured_breakpoint']
                for _ in range(2):
                    assert (await call(owner, 'debug_get_call_stack'))['frames'][0]['line'] == 18
                variables = await call(owner, 'debug_get_variables')
                assert 'variables' in variables
                await asyncio.sleep(.5)
                rows = log(address)
                assert sum(r['Tool'] == 'debug_get_call_stack' for r in rows) >= 2
                assert any(r['Tool'] == 'debug_get_variables' for r in rows) and not task.done()
                print('Stopped on line 18, monitor updated before continue', flush=True)
            finally:
                await owner.call_tool('debug_clear_breakpoint', {})
                await owner.call_tool('debug_continue', {})
                assert (await task)['success']
        finally:
            await owner.call_tool('debug_detach', {})


async def run(args):
    if not __debug__ or STANDS.resolve(strict=True) != STANDS:
        raise RuntimeError('Expected isolated stand and enabled assertions')
    exe, epf = (p.resolve(strict=True) for p in (args.exe, args.epf))
    assert all(p.is_relative_to(LOCAL) for p in (exe, epf))
    work = Path(tempfile.mkdtemp(prefix='http-', dir=STANDS))
    print('Stand', work.name, args.route, flush=True)
    env = dict(os.environ, LOCALAPPDATA=str(work), NO_PROXY='127.0.0.1,localhost')
    os.environ['NO_PROXY'] = env['NO_PROXY']
    db, database = prepare(work, env)
    with ExitStack() as stack:
        def spawn(name, cmd, thin=False, extra=None):
            log_file = stack.enter_context((work / (name + '.log')).open('wb'))
            si = subprocess.STARTUPINFO()
            si.dwFlags |= subprocess.STARTF_USESHOWWINDOW
            si.wShowWindow = subprocess.SW_HIDE
            child = subprocess.Popen(cmd, cwd=work, env={**env, **(extra or {})}, stdout=log_file,
                                     stderr=log_file, startupinfo=si, creationflags=0 if thin else subprocess.CREATE_NO_WINDOW)
            stack.callback(close_client if thin else stop, child)
            return child

        port = free_port()
        dbgs = spawn('dbgs', [CLIENT.parent / 'dbgs.exe', '--addr=' + HOST, f'--port={port}'])
        await ready(port, dbgs)
        owned_listener(port, dbgs)
        exchange = work / 'exchange'
        exchange.mkdir()
        cfg = work / 'config.json'
        embedded = args.route == 'embedded'
        direct = args.route == 'local'
        file = args.route.endswith('file')
        go = free_port()
        address = f'http://{HOST}:{go}'
        normal = f'{address}/mcp?channel={CHANNEL}'
        settings = dict(port=go, channels=[], auto_register=True, require_identity_v2=True,
                        monitor=dict(enabled=True, use_password=False))
        def start_proxy():
            cfg.write_text(json.dumps(settings), encoding='utf-8')
            flags = ['-debug-dbgs-port', str(port)] if embedded or direct else ['-debug-file'] if file else []
            return spawn('proxy', [exe, '-config', cfg, '-journal-copy', work / 'journal/operations.sqlite3',
                                   '-exchange', exchange, *flags])

        if embedded:
            proxy = start_proxy()
            await ready(go, proxy)
            built_in = free_port()
            normal = f'http://{HOST}:{built_in}/mcp'
            params = f'startup;mode=embedded;channel={CHANNEL};port={built_in};debug_proxy_port={go}'
        else:
            addr = f'file://{exchange}' if file else address
            params = f'startup;mode=proxy;url={addr};channel={CHANNEL};debug_dbgs_port={port}'
        with socket.socket() as reserve:
            if not embedded:
                reserve.setsockopt(socket.SOL_SOCKET, socket.SO_EXCLUSIVEADDRUSE, 1)
                reserve.bind((HOST, go))
            thin = spawn('thin', [
                CLIENT, 'ENTERPRISE', '/F', db, '/N', 'ToolkitTester', '/DEBUG', '-http', '-attach',
                '/DEBUGGERURL', f'http://{HOST}:{port}', '/Execute', epf, '/C', params,
                '/DisableStartupDialogs', '/DisableStartupMessages', '/Out', work / 'client.log',
            ], thin=True)
            base = await discover(port, dbgs, thin)
        if embedded:
            await ready(built_in, thin)
        else:
            target = dict(database_id=database, infobase_id=base)
            if direct:
                settings['debug_local_channels'] = {CHANNEL: target}
            else:
                settings['debug_http_channels'] = {CHANNEL: dict(target, port=port, share_file_profiles=file)}
            if file:
                settings.update(debug_file_channels=[CHANNEL], debug_file_endpoints={CHANNEL: f'http://{HOST}:{port}'})
            proxy = start_proxy()
            await ready(go, proxy)
            async with httpx.AsyncClient(trust_env=False, timeout=25) as http:
                for _ in range(90):
                    status = (await http.get(f'{address}/1c/status?channel={CHANNEL}')).json()
                    if status.get('database_id') == database and status.get('session_count') == 1:
                        break
                    await asyncio.sleep(.5)
                else:
                    raise TimeoutError('Registration')
        owned_listener(go, proxy)
        await asyncio.sleep(3)
        if args.route.startswith('python'):
            from python_debug_stand import exercise
            py_port, key = free_port(), secrets.token_hex(32)
            binding = {CHANNEL: dict(port=go, database_id=database, key_sha256=__import__('hashlib').sha256(key.encode()).hexdigest())}
            py = spawn('python', [sys.executable, '-m', 'onec_mcp_toolkit_proxy'], extra={
                'PORT': str(py_port), 'PYTHONPATH': str(ROOT), 'LOG_LEVEL': 'INFO', 'DEBUG': '0',
                'TOOLKIT_GO_DEBUG_CHANNELS': json.dumps(binding)})
            await ready(py_port, py)
            await exercise(py_port, key, args.route[7:], first_sse=args.first_sse)
        else:
            for sse in ([False] if direct else [False, True]):
                print('SSE' if sse else 'Streamable HTTP', flush=True)
                await breakpoint(normal, address + '/debug/mcp' if direct else normal, address, sse)
                if not direct and not args.short:
                    await history(normal, embedded=embedded, http_poll=not embedded, sse=sse)
        async with session(normal) as reader:
            await compare(reader, address, work)
            if args.route == 'http':
                await replay(reader)


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('route', choices=['http', 'file', 'embedded', 'local', 'python-http', 'python-file'])
    parser.add_argument('--exe', type=Path, required=True)
    parser.add_argument('--epf', type=Path, required=True)
    parser.add_argument('--short', action='store_true')
    parser.add_argument('--first-sse', action='store_true', help='Swap the two client protocols on Python routes')
    asyncio.run(run(parser.parse_args()))
