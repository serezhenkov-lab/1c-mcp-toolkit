"""Verify HTTP debug history or discovery on a disposable DebugMcpPilot copy.

The fixture is .local/parity093/file1/1Cv8.1CD. Supply --exe and --epf under
.local. Each run writes its own journal and catalog under .local/parity093/http-*.
"""
import argparse
import asyncio
from contextlib import ExitStack, closing
import hashlib
import json
import os
from pathlib import Path
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
from uuid import UUID, uuid4
import xml.etree.ElementTree as ET

import httpx
import win32con
import win32gui
import win32process

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent
LOCAL = ROOT / '.local'
STANDS = LOCAL / 'parity093'
sys.path[:0] = [str(ROOT / 'tests'), str(HERE)]
from catalog_stand import DEBUG, MEASURE, free_port, ready
from local_file_stand import CLIENT, checked_copy, stop
from profile_runtime import session

CHANNEL = 'alpha'
FIXTURE = 'cfa7b49443fd2ba776d3a52b101a3485dfbd407f04ff95082773a9cb44006703'
HOST = '127.0.0.1'


def prepare(work, env):
    db = work / 'db'
    db.mkdir()
    checked_copy(STANDS / 'file1/1Cv8.1CD', db / '1Cv8.1CD', FIXTURE)
    output = subprocess.check_output(
        ['pwsh', '-NoProfile', '-NonInteractive', '-File', HERE / 'http_debug_preflight.ps1',
         '-Stand', work], cwd=work, env=env, timeout=60, creationflags=subprocess.CREATE_NO_WINDOW)
    raw, = [line[8:] for line in output.splitlines() if line.startswith(b'fixture=')]
    guid = UUID(raw.decode('ascii'))
    fields = json.dumps(['v2', 'own', str(guid)], separators=(',', ':'))
    print('Preflight OK: DebugMcpPilot, ToolkitTester, warning off, shared ID verified', flush=True)
    return db, hashlib.sha256(fields.encode()).hexdigest()


def close_client(child):
    def close_window(hwnd, _):
        if (win32process.GetWindowThreadProcessId(hwnd)[1] == child.pid
                and win32gui.GetClassName(hwnd).startswith('V8TopLevelFrame')):
            win32gui.PostMessage(hwnd, win32con.WM_CLOSE, 0, 0)

    if child.poll() is None:
        try:
            win32gui.EnumWindows(close_window, None)
            child.wait(timeout=15)
        except subprocess.TimeoutExpired:
            pass
        finally:
            stop(child)


def owned_listener(port, process):
    if process.poll() is not None:
        raise RuntimeError(f'Child {process.pid} exited before listener check')
    subprocess.run([
        'pwsh', '-NoProfile', '-NonInteractive', '-Command',
        f'$null = Get-NetTCPConnection -State Listen -LocalAddress {HOST} '
        f'-LocalPort {port} -OwningProcess {process.pid} -ErrorAction Stop',
    ], timeout=20, check=True, creationflags=subprocess.CREATE_NO_WINDOW)


async def discover(port, dbgs, child):
    """Query our dedicated dbgs directly. The service UI never attaches to a target."""
    endpoint = f'http://{HOST}:{port}/e1crdbg/rdbg'
    ui = str(uuid4())
    headers = {'User-Agent': '1CV8', 'Content-Type': 'application/xml; charset=utf-8',
               'Accept': 'application/xml'}
    async with httpx.AsyncClient(trust_env=False, follow_redirects=False, timeout=5) as client:
        async def command(name, payload=''):
            if dbgs.poll() is not None:
                raise RuntimeError('Test dbgs exited')
            body = ('<?xml version="1.0" encoding="UTF-8"?>'
                    '<request xmlns="http://v8.1c.ru/8.3/debugger/debugRDBGRequestResponse">'
                    '<infoBaseAlias>DefAlias</infoBaseAlias>'
                    f'<idOfDebuggerUI>{ui}</idOfDebuggerUI>{payload}</request>')
            reply = await client.post(endpoint, params={'cmd': name}, content=body, headers=headers)
            reply.raise_for_status()
            response = ET.fromstring(reply.content) if reply.content.strip() else ET.Element('response')
            result = (response.findtext('{*}result') or '').strip()
            extra = {'attachDebugUI': ('registered',), 'detachDebugUI': ('1', 'unregistered')}
            if result not in ('', 'ok', 'success', *extra.get(name, ())):
                raise RuntimeError(f'dbgs rejected {name}')
            return response

        await command('attachDebugUI', '<options><foregroundAbility>true</foregroundAbility></options>')
        try:
            deadline = time.monotonic() + 45
            while time.monotonic() < deadline:
                if child.poll() is not None:
                    raise RuntimeError('Thin client exited before registration in dbgs')
                reply = await command('getDbgAllTargetStates')
                targets = reply.findall('{*}item/{*}targetID')
                clients = [t for t in targets if t.findtext('{*}targetType') in ('Client', 'ManagedClient')]
                if clients:
                    if len(clients) != 1 or clients[0].findtext('{*}targetType') != 'ManagedClient':
                        raise RuntimeError('Expected exactly one managed client on dedicated dbgs')
                    target = clients[0]
                    base = UUID(target.findtext('{*}infoBaseInstanceID') or '')
                    number = int(target.findtext('{*}seanceNo') or '0')
                    if not base.int or number < 1 or not UUID(target.findtext('{*}seanceId') or '').int:
                        raise RuntimeError('Missing infobase or session identity')
                    print('dbgs: single ManagedClient, session', number, flush=True)
                    return str(base)
                await asyncio.sleep(.15)
            raise TimeoutError('No managed client reported by test dbgs')
        finally:
            await command('detachDebugUI')


async def wait_binding(journal, expected, processes):
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        if any(p.poll() is not None for p in processes):
            raise RuntimeError('A stand process exited before registration')
        with closing(sqlite3.connect(journal.as_uri() + '?mode=ro', uri=True)) as db:
            rows = db.execute('SELECT name, database_id, file, dynamic FROM channel_binding').fetchall()
        if rows:
            if rows != [(CHANNEL, expected, 0, 1)]:
                raise RuntimeError('Unexpected channel, database ID or transport')
            print('Registered dynamic HTTP channel with matching database ID', flush=True)
            return
        await asyncio.sleep(.5)
    raise TimeoutError('No HTTP registration in the isolated journal')


async def wait_catalog(url, sse, work):
    # A second form poll proves its lease after the initial registration.
    # A new session is required for the updated publication. Never retry a call.
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        async with session(url, sse=sse) as client:
            tools = (await client.list_tools()).tools
            await asyncio.sleep(.25)
            names = [t.name for t in tools if t.name.startswith('debug_')]
        if names:
            if sorted(names) != sorted(DEBUG | MEASURE):
                raise RuntimeError('Unexpected debug catalog', names)
            folder = work / 'result' / 'http-debug'
            folder.mkdir(parents=True)
            capture = {t.name: t.inputSchema for t in tools}
            assert len(capture) == len(tools) == 37, 'Unexpected or duplicate tools'
            filename = 'sse_client.json' if sse else 'streamablehttp_client.json'
            (folder / filename).write_text(json.dumps(capture), encoding='utf-8')
            print('HTTP debug catalog OK:', len(names), flush=True)
            return
        await asyncio.sleep(1)
    raise TimeoutError('No debug catalog after HTTP registration')


async def run(args):
    if not __debug__:
        raise RuntimeError('Python assertions must be enabled for the stand checks')
    if args.discovery:
        from catalog_discovery_runtime import pilot
    else:
        from profile_history_runtime import check
    if STANDS.resolve(strict=True) != STANDS:
        raise ValueError('Expected .local/parity093 inside the workspace')
    exe, epf = (p.resolve(strict=True) for p in (args.exe, args.epf))
    for path, suffix in [(exe, '.exe'), (epf, '.epf')]:
        if not path.is_file() or path.suffix.lower() != suffix or not path.is_relative_to(LOCAL):
            raise ValueError(f'Expected a local test {suffix} under .local')
    work = Path(tempfile.mkdtemp(prefix='http-', dir=STANDS))
    print('Stand', work.name, flush=True)
    env = dict(os.environ, LOCALAPPDATA=str(work), NO_PROXY='127.0.0.1,localhost')
    os.environ['NO_PROXY'] = env['NO_PROXY']
    db, database_id = prepare(work, env)
    with ExitStack() as stack:
        def spawn(label, command, *, thin=False):
            log = stack.enter_context((work / (label + '.log')).open('wb'))
            startup = subprocess.STARTUPINFO()
            startup.dwFlags |= subprocess.STARTF_USESHOWWINDOW
            startup.wShowWindow = subprocess.SW_HIDE
            process = subprocess.Popen(command, cwd=work, env=env, stdout=log, stderr=log,
                                       creationflags=0 if thin else subprocess.CREATE_NO_WINDOW,
                                       startupinfo=startup)
            stack.callback(close_client if thin else stop, process)
            return process

        debug_port = free_port()
        dbgs = spawn('dbgs', [CLIENT.parent / 'dbgs.exe', '--addr=' + HOST, f'--port={debug_port}'])
        await ready(debug_port, dbgs)
        owned_listener(debug_port, dbgs)

        # Reserve the local proxy port until this same live client supplies the
        # dbgs instance UUID. Do not restart the client or infer UUID stability.
        with socket.socket() as reserved:
            reserved.setsockopt(socket.SOL_SOCKET, socket.SO_EXCLUSIVEADDRUSE, 1)
            reserved.bind((HOST, 0))
            port = reserved.getsockname()[1]
            address = f'http://{HOST}:{port}'
            params = f'startup;mode=proxy;url={address};channel={CHANNEL};debug_dbgs_port={debug_port}'
            child = spawn('thin', [
                CLIENT, 'ENTERPRISE', '/F', db, '/N', 'ToolkitTester', '/DEBUG', '-http', '-attach',
                '/DEBUGGERURL', f'http://{HOST}:{debug_port}', '/Execute', epf, '/C', params,
                '/DisableStartupDialogs', '/DisableStartupMessages', '/Out', work / 'client.log',
            ], thin=True)
            infobase_id = await discover(debug_port, dbgs, child)
            cfg = work / 'config.json'
            cfg.write_text(json.dumps({
                'port': port, 'channels': [], 'auto_register': True, 'require_identity_v2': True,
                'monitor': {'enabled': False},
                'debug_http_channels': {CHANNEL: {'port': debug_port, 'database_id': database_id,
                                                   'infobase_id': infobase_id}},
            }), encoding='utf-8')
        journal = work / 'journal/operations.sqlite3'
        proxy = spawn('proxy', [exe, '-config', cfg, '-journal-copy', journal, '-exchange', work / 'exchange'])
        await ready(port, proxy)
        owned_listener(port, proxy)
        await wait_binding(journal, database_id, (dbgs, child, proxy))
        url = f'{address}/mcp?channel={CHANNEL}'
        await asyncio.sleep(3)
        await wait_catalog(url, args.sse, work)
        if args.discovery:
            await pilot(url, sse=args.sse, work=work)
        else:
            await check(url, http_poll=True, breakpoint=True, sse=args.sse)
    print('PASS HTTP polling,', 'SSE' if args.sse else 'Streamable HTTP',
          'discovery' if args.discovery else 'history', flush=True)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--exe', type=Path, required=True)
    parser.add_argument('--epf', type=Path, required=True)
    parser.add_argument('--sse', action='store_true')
    parser.add_argument('--discovery', action='store_true', help='Check catalog discovery instead of profile history')
    asyncio.run(run(parser.parse_args()))
