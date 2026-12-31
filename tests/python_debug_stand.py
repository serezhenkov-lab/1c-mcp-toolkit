"""Windows-only Python → GoProxy → DebugMcpPilot stand. No installed proxy."""
import argparse
import asyncio
from contextlib import ExitStack
import hashlib
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import tempfile
import time

import httpx

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / 'go-proxy'))
from http_debug_stand import (CHANNEL, CLIENT, HOST, LOCAL, STANDS, close_client, discover,
                              free_port, owned_listener, prepare, ready, stop)
from catalog_stand import DEBUG, MEASURE
from profile_runtime import CLIENT as MODULE, call, check_identity, session


def capture(tools, transport, sse):
    schemas = {tool.name: tool.inputSchema for tool in tools}
    assert len(schemas) == len(tools) == (37 if transport == 'http' else 38)
    assert {name for name in schemas if name.startswith('debug_')} == DEBUG | MEASURE
    root = os.getenv('TOOLKIT_PYTHON_DEBUG_SCHEMA_DIR')
    if root:
        folder = Path(root) / f'python-{transport}-debug'
        folder.mkdir(parents=True, exist_ok=True)
        path = folder / ('sse_client.json' if sse else 'streamablehttp_client.json')
        path.write_text(json.dumps(schemas), encoding='utf-8')
    print(transport, 'SSE' if sse else 'Streamable HTTP', len(schemas), 'tools', flush=True)


async def exercise(port, key, transport, *, first_sse=False):
    headers = {'X-Toolkit-Profile-Key': key}
    url = f'http://{HOST}:{port}/mcp?channel={CHANNEL}'
    async with httpx.AsyncClient(trust_env=False) as http:
        for bad in [{}, {'X-Toolkit-Profile-Key': secrets.token_hex(32)},
                    [('X-Toolkit-Profile-Key', key)] * 2]:
            assert (await http.post(url, headers=bad, json={})).status_code == 404
        assert (await http.get(f'http://{HOST}:{port}/1c/poll?channel={CHANNEL}')).status_code == 404

    async def run(client, method):
        value = await call(client, 'execute_code', execution_context='client',
                           code=f'Результат = PilotClient.{method}();')
        assert value['success'] and value['data'] == 'PILOT-CLIENT:42/TEST-SERVER:2/TEST-SERVER:4/TEST-SERVER:6'

    def connect(first):
        return session(url, headers, sse=first_sse if first else not first_sse)

    async with connect(True) as owner, connect(False) as reader:
        for client, sse in [(owner, first_sse), (reader, not first_sse)]:
            capture((await client.list_tools()).tools, transport, sse)
            assert (await call(client, 'get_channel_status'))['transport'] == transport
            assert (await call(client, 'list_channels'))['channel_count'] == 1
        await check_identity(reader)
        status = await call(owner, 'debug_status')
        assert status['available'] and status.get('profiles_available') is not False, status.get('reason')
        assert (await owner.call_tool('debug_attach', {'dbgs_port': 1})).isError
        await call(owner, 'debug_attach')
        try:
            await call(owner, 'debug_set_breakpoint', object_id=MODULE, line=18)
            task = asyncio.create_task(run(reader, 'ПроверитьСервер'))
            try:
                assert (await call(owner, 'debug_wait_for_stop'))['configured_breakpoint']
                assert (await call(owner, 'debug_get_call_stack'))['frames'][0]['line'] == 18
                locals_ = await call(owner, 'debug_get_variables')
                assert locals_['frame']['line'] == 18 and locals_['variables']
                assert (await owner.call_tool('debug_detach', {'extra': True})).isError
                assert (await call(owner, 'debug_get_call_stack'))['frames'][0]['line'] == 18
                async with connect(False) as other:
                    for command in ('debug_get_call_stack', 'debug_get_variables', 'debug_continue'):
                        assert (await other.call_tool(command, {})).isError, command
                assert not task.done()
            finally:
                assert (await call(owner, 'debug_clear_breakpoint'))['success']
                assert (await call(owner, 'debug_continue'))['success']
                await task
            print('Breakpoint, stack, variables, isolation and continue passed', flush=True)
            start = await call(owner, 'debug_measure_start', include_server=True,
                               scenario='Python pilot', timeout_seconds=90)
            assert start['recoverable']
            assert (await owner.call_tool('debug_measure_stop', {'measurement_id': ''})).isError
        except BaseException:
            await owner.call_tool('debug_detach', {})
            raise

    async with connect(False) as new, connect(True) as reader:
        first = start['measurement_id']
        await call(new, 'debug_measure_recover', measurement_id=first)
        try:
            await call(new, 'debug_measure_extend', measurement_id=first, timeout_seconds=15)
            for method in ('ПроверитьСервер', 'ПроверитьПакетом'):
                if method == 'ПроверитьСервер':
                    mid = first
                else:
                    mid = (await call(new, 'debug_measure_start', include_server=True,
                                      scenario='Python pilot', timeout_seconds=90))['measurement_id']
                await run(reader, method)
                result = await call(new, 'debug_measure_stop', measurement_id=mid)
                assert not result['partial'] and result['all_targets_received']
                assert {t['target_type'] for t in result['targets']} == {'ManagedClient', 'ServerEmulation'}
                await call(new, 'debug_measure_clear', measurement_id=mid)
                page = await call(new, 'debug_measure_results', measurement_id=mid, object_id=MODULE,
                                  server_calls_only=True)
                assert [(r['line'], r['count']) for r in page['rows']] == [
                    (18, 3) if mid == first else (25, 1)]
            await call(new, 'debug_measure_pin', measurement_id=first, pinned=True)
            diff = await call(new, 'debug_measure_compare', before_id=first, after_id=mid)
            assert diff['before']['pinned'] and diff['matched'] and not diff['partial']
            await call(new, 'debug_measure_pin', measurement_id=first, pinned=False)
            await call(new, 'debug_measure_delete', measurement_id=mid)
            assert (await new.call_tool('debug_measure_results', {'measurement_id': mid})).isError
            assert len((await call(new, 'debug_measure_list'))['items']) == 1
        finally:
            assert (await call(new, 'debug_detach'))['success']
        print('Recovery, client/server measures, comparison, pin and deletion passed', flush=True)

    async with connect(False) as owner:
        await call(owner, 'debug_attach')
        timed = await call(owner, 'debug_measure_start', include_server=True,
                           scenario='Python timer', timeout_seconds=6)
    async with connect(True) as reader:
        active = timed['measurement_id']
        await call(reader, 'debug_measure_recover', measurement_id=active)
        await run(reader, 'ПроверитьСервер')
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            await asyncio.sleep(.8)
            items = (await call(reader, 'debug_measure_list'))['items']
            saved = [item for item in items if item['measurement_id'] == active]
            if saved:
                assert len(saved) == 1 and saved[0]['reason'] == 'timeout' and not saved[0]['partial']
                break
        else:
            raise TimeoutError('No timeout profile')
        print('Reverse recovery and timer passed', flush=True)


async def offline(port, key):
    async with session(f'http://{HOST}:{port}/mcp?channel={CHANNEL}', {'X-Toolkit-Profile-Key': key}) as reader:
        status = await reader.call_tool('debug_status', {})
        assert status.isError or status.structuredContent['available'] is False
        assert (await reader.call_tool('debug_attach', {})).isError
        await check_identity(reader)
        print('Unavailable dbgs refused, application still working', flush=True)


async def main(args):
    if not __debug__ or STANDS.resolve(strict=True) != STANDS:
        raise ValueError('Expected the disposable fixture directory and enabled assertions')
    exe, epf = (p.resolve(strict=True) for p in (args.exe, args.epf))
    for path, suffix in [(exe, '.exe'), (epf, '.epf')]:
        if not path.is_file() or path.suffix.lower() != suffix or not path.is_relative_to(LOCAL):
            raise ValueError(f'Expected a local test {suffix} under .local')
    # The existing COM preflight rejects any other fixture directory.
    work = Path(tempfile.mkdtemp(prefix='http-', dir=STANDS))
    print('Stand', work.name, flush=True)
    env = dict(os.environ, LOCALAPPDATA=str(work), NO_PROXY='127.0.0.1,localhost')
    for field in ('FILE_BRIDGE_ROOT', 'FILE_BRIDGE_CHANNELS', 'TOOLKIT_GO_DEBUG_CHANNELS'):
        env.pop(field, None)
    os.environ['NO_PROXY'] = env['NO_PROXY']
    db, database = prepare(work, env)
    with ExitStack() as stack:
        def spawn(name, command, *, thin=False, extra=None):
            log = stack.enter_context((work / (name + '.log')).open('wb'))
            startup = subprocess.STARTUPINFO()
            startup.dwFlags |= subprocess.STARTF_USESHOWWINDOW
            startup.wShowWindow = subprocess.SW_HIDE
            child = subprocess.Popen(command, cwd=work, env={**env, **(extra or {})}, stdout=log, stderr=log,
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
            address = f'http://{HOST}:{go}' if args.transport == 'http' else f'file://{exchange}'
            params = f'startup;mode=proxy;url={address};channel={CHANNEL};debug_dbgs_port={debug}'
            thin = spawn('thin', [
                CLIENT, 'ENTERPRISE', '/F', db, '/N', 'ToolkitTester', '/DEBUG', '-http', '-attach',
                '/DEBUGGERURL', f'http://{HOST}:{debug}', '/Execute', epf, '/C', params,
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
        proxy = spawn('proxy', [exe, '-config', cfg, '-journal-copy', work / 'journal/operations.sqlite3',
                                '-exchange', exchange, '-debug-file'])
        await ready(go, proxy)
        owned_listener(go, proxy)
        async with httpx.AsyncClient(trust_env=False) as http:
            deadline = time.monotonic() + 65
            while time.monotonic() < deadline:
                if any(c.poll() is not None for c in (proxy, dbgs, thin)):
                    raise RuntimeError('Test child exited before registration')
                status = (await http.get(f'http://{HOST}:{go}/1c/status?channel={CHANNEL}')).json()
                if (status.get('database_id') == database and status.get('session_count') == 1
                        and status.get('current_transport') == args.transport and status.get('debug_target_bound')
                        and status.get('debug_profile_key_bound')):
                    break
                await asyncio.sleep(.5)
            else:
                raise TimeoutError('No unambiguous registration with profile isolation')
        print('Verified registration, transport, database and debug binding', flush=True)
        port = free_port()
        key = secrets.token_hex(32)
        binding = {CHANNEL: {'port': go, 'database_id': database,
                             'key_sha256': hashlib.sha256(key.encode()).hexdigest()}}
        python = spawn('python', [sys.executable, '-m', 'onec_mcp_toolkit_proxy'], extra={
            'PORT': str(port), 'PYTHONPATH': str(ROOT), 'LOG_LEVEL': 'INFO', 'DEBUG': '0',
            'TOOLKIT_GO_DEBUG_CHANNELS': json.dumps(binding)})
        await ready(port, python)
        owned_listener(port, python)
        await exercise(port, key, args.transport)
        stop(dbgs)
        await offline(port, key)
        assert key.encode() not in (work / 'python.log').read_bytes()
    print('PASS', args.transport, flush=True)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('transport', choices=('http', 'file'))
    parser.add_argument('--exe', type=Path, required=True)
    parser.add_argument('--epf', type=Path, required=True)
    asyncio.run(main(parser.parse_args()))
