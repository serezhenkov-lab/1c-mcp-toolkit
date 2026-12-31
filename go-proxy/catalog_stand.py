"""Check a compatible pair or an AC-07 fixture on a disposable Windows stand."""
import argparse
import base64
import asyncio
from collections import Counter
from contextlib import ExitStack, closing
from datetime import timedelta
import json
import os
from pathlib import Path
import socket
import sqlite3
import subprocess
import sys
import tempfile

import httpx
from mcp import ClientSession
from mcp.client.sse import sse_client
from mcp.client.streamable_http import streamablehttp_client

from channel_stand import ROOT, form, start_proxy, stop, verify_form


DEBUG = set('''debug_status debug_attach debug_set_breakpoint debug_wait_for_stop debug_get_call_stack
               debug_get_variables debug_continue debug_clear_breakpoint debug_detach'''.split())
MEASURE = {'debug_measure_' + op for op in 'start stop results clear list pin delete extend recover compare'.split()}


def free_port():
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        return listener.getsockname()[1]


def check_read_history(work, port, *, has_items):
    """Only the isolated monitor for this run. Do not read arguments or results."""
    history = work / f'1C-MCP-Toolkit-monitor-{port}' / 'calls.sqlite3'
    with closing(sqlite3.connect(history.resolve(strict=True).as_uri() + '?mode=ro', uri=True)) as db:
        totals = db.execute('SELECT tool,outcome,count(*) FROM calls GROUP BY 1,2 ORDER BY 1,2').fetchall()
        daily = db.execute('SELECT tool,outcome,sum(n) FROM daily GROUP BY 1,2 ORDER BY 1,2').fetchall()
        assert totals == daily, 'Daily and retained counts differ'
        records = [json.loads(r[0]) for r in db.execute('SELECT record FROM calls')]
    issued = [r for r in records if r['Job']]
    expected = {'get_metadata', 'get_access_rights', 'get_event_log', 'get_bsl_syntax_help', 'get_screenshot'}
    if has_items:
        expected |= {'get_link_of_object', 'get_object_by_link', 'find_references_to_object'}
    # One channel marker plus two queries and one of each read per protocol.
    assert Counter(r['Tool'] for r in issued) == Counter(dict.fromkeys(expected, 2), execute_query=5)
    assert len(issued) == len({r['Job'] for r in issued})
    assert all(r['Order'].count('dispatched') == r['Order'].count('received') == 1
               and r['Receipt'] and r['Outcome'] == 'success' for r in issued)
    assert all(not r['Job'] for r in records if r['Tool'] in ('get_channel_status', 'list_channels',
                                                              'get_operation_by_request_id'))
    assert ('get_operation_by_request_id', 'error', 6) in totals
    print('Monitor and daily OK', len(records), 'calls,', len(issued), 'dispatches', flush=True)


async def verify_reads(client, names):
    """Run on a disposable MVPTester copy. Never print form or database contents."""
    async def check(name, args, *, reject=False):
        reply = await client.call_tool(name, args)
        if reply.isError:
            assert reject, (name, 'MCP error')
            return
        if name == 'get_screenshot' and not reject:
            images = [c for c in reply.content if c.type == 'image']
            if not images:
                body = reply.structuredContent or json.loads(reply.content[0].text)
                error = body.get('result', body).get('error', 'no image block')
                raise AssertionError((name, str(error)[:120]))
            assert len(images) == 1 and images[0].mimeType == 'image/png', name
            assert base64.b64decode(images[0].data, validate=True).startswith(b'\x89PNG\r\n\x1a\n'), name
            return
        payload = reply.structuredContent or json.loads(reply.content[0].text)
        result = payload.get('result', payload)
        assert result.get('success') is not reject, (name, 'refusal' if reject else 'success')
        return result

    for name in ('get_channel_status', 'list_channels'):
        if name in names:
            state = await check(name, {})
            if name == 'list_channels':
                assert state['channel_count'] == 1
            print('read OK', name, flush=True)
    if 'get_operation_by_request_id' in names:
        for key in ('absent-on-clean-stand', '', 'x' * 129):
            await check('get_operation_by_request_id', {'request_id': key}, reject=True)
        print('lookup misses OK', flush=True)
    data = await check('execute_query', {
        'query': 'ВЫБРАТЬ ПЕРВЫЕ 1 Т.Ссылка КАК Объект ИЗ Справочник.Номенклатура КАК Т'})
    cases = [
        ('get_metadata', {'filter': 'Справочник.Номенклатура', 'limit': 2}),
        ('get_access_rights', {'metadata_object': 'Справочник.Номенклатура', 'user_name': 'MVPTester'}),
        ('get_event_log', {'limit': 2}),
        ('get_bsl_syntax_help', {'keywords': ['Массив', 'Добавить'], 'limit': 2}),
    ]
    if data.get('data'):
        ref = data['data'][0]['Объект']
        link = await check('get_link_of_object', {'object_description': ref})
        assert link.get('data'), 'empty link'
        print('read OK get_link_of_object', flush=True)
        cases.extend([
            ('get_object_by_link', {'link': link['data']}),
            ('find_references_to_object', {'target_object_description': ref,
                                           'search_scope': ['documents'], 'limit_hits': 3}),
        ])
    else:
        print('SKIP link, object, references — fixture has no items', flush=True)
    cases.append(('get_screenshot', {'target': 'toolkit', 'scale_percent': 20}))
    for name, args in cases:
        await check(name, args)
        print('read OK', name, flush=True)
    return bool(data.get('data'))


async def inspect(url, probe, transport, embedded_debug=False, legacy_debug=False, legacy_sse=False, reads=False):
    async with transport(url) as streams:
        async with ClientSession(*streams[:2], read_timeout_seconds=timedelta(seconds=18)) as client:
            version = await client.initialize()
            tools = (await client.list_tools()).tools
            names = sorted(t.name for t in tools)
            print(transport.__name__, version.protocolVersion, len(names), ','.join(names), flush=True)
            assert len(names) == len(set(names))
            assert ('catalog_probe' in names) == probe
            assert 'execute_query' in names

            async def call(name, arguments):
                response = await client.call_tool(name, arguments)
                if response.isError:
                    return {'error': response.content[0].text[:180], 'success': False}
                if response.structuredContent is not None:
                    return response.structuredContent.get('result', response.structuredContent)
                return json.loads(response.content[0].text)

            if embedded_debug:
                debug = {name for name in names if name.startswith('debug_')}
                expected = DEBUG if legacy_debug else DEBUG | MEASURE
                assert debug == (set() if transport == sse_client and (legacy_debug or legacy_sse) else expected), debug
                if debug:
                    status = await call('debug_status', {})
                    assert status.get('available') is False, status
                    if not legacy_debug:
                        assert (await call('debug_measure_list', {}))['items'] == []
                        refused = await call('debug_measure_start', {})
                        assert refused.get('success') is False and 'attach' in refused['error'], refused
                    print('debug_status: no target', flush=True)
            if probe:
                schema = next(t.inputSchema for t in tools if t.name == 'catalog_probe')
                assert schema['required'] == ['value'] and schema['additionalProperties'] is False
                assert schema['properties'] == {'value': {'type': 'string'}}
                answer = await call('catalog_probe', {'value': 'probe'})
                assert answer.get('success') and answer['data'] == 'probe', str(answer)[:240]
                for invalid in ({}, {'value': 1}, {'value': 'probe', 'extra': True}):
                    rejected = await call('catalog_probe', invalid)
                    assert rejected.get('success') is False, str(rejected)[:240]
                print('probe returned, 3 invalid calls rejected', flush=True)
            query = await call('execute_query', {'query': 'ВЫБРАТЬ 42 КАК Ответ', 'limit': 1})
            assert query.get('success') and query['data'] == [{'Ответ': 42}], str(query)[:240]
            print('query OK', flush=True)
            has_items = await verify_reads(client, names) if reads else None
            return {t.name: t.inputSchema for t in tools}, has_items


async def run(args, *, verify=None):
    work = args.stand.resolve(strict=True)
    if work.parent != (ROOT / '.local').resolve() or not work.name.startswith('catalog'):
        raise ValueError('Use a new catalog stand inside .local')
    subprocess.run(['pwsh', '-NoProfile', '-File', Path(__file__).with_name('channel_preflight.ps1'),
                    '-Stand', work], check=True)
    os.environ['LOCALAPPDATA'] = str(work)
    folder = Path(tempfile.mkdtemp(dir=work, prefix=args.route + '-'))
    port = free_port()
    http = f'http://127.0.0.1:{port}'
    address, built_in, debug_port = http, None, None
    endpoint = http + '/mcp'
    channel = 'catalog'
    with ExitStack() as stack:
        if args.route in ('embedded', 'embedded-debug'):
            built_in = port
            if args.route == 'embedded-debug':
                # Exercise the published catalog without contacting an installed debugger.
                offline = stack.enter_context(socket.socket())
                offline.bind(('127.0.0.1', 0))
                debug_port = free_port()
                cfg = folder / 'config.json'
                cfg.write_text(json.dumps(dict(port=debug_port, channels=[], auto_register=True)))
                proxy = start_proxy(folder, cfg, args.exe.resolve(strict=True), False,
                                    debug_dbgs_port=offline.getsockname()[1])
                stack.callback(stop, proxy)
                await ready(debug_port, proxy)
        else:
            if args.route in ('python', 'python-file'):
                env = dict(os.environ, RESPONSE_FORMAT='json', PORT=str(port), TIMEOUT='12')
                for key in ('FILE_BRIDGE_ROOT', 'FILE_BRIDGE_CHANNELS', 'OPERATION_JOURNAL_DIR', 'PYTHONPATH'):
                    env.pop(key, None)
                env['OPERATION_JOURNAL_DIR'] = str(folder / 'journal')
                if args.route == 'python-file':
                    env.update(FILE_BRIDGE_ROOT=str(folder / 'exchange'), FILE_BRIDGE_CHANNELS=channel)
                    address = 'file://' + env['FILE_BRIDGE_ROOT']
                log = stack.enter_context((folder / 'python.log').open('wb'))
                proxy = subprocess.Popen([
                    sys.executable, '-B', '-m', 'uvicorn', 'onec_mcp_toolkit_proxy.server:app',
                    '--host', '127.0.0.1', '--port', str(port), '--http', 'h11',
                ], env=env, cwd=args.python_root, stdout=log, stderr=log, creationflags=subprocess.CREATE_NO_WINDOW)
            else:
                cfg = folder / 'config.json'
                cfg.write_text(json.dumps(dict(port=port, channels=[], auto_register=True)))
                proxy = start_proxy(folder, cfg, args.exe.resolve(strict=True), False)
                if args.route == 'file':
                    address = 'file://' + str(folder / 'exchange')
            stack.callback(stop, proxy)
            endpoint += '?channel=' + channel
            await ready(port, proxy)
        child = stack.enter_context(form(work, args.epf.resolve(strict=True), 'qa1', channel,
                                        address, embedded_port=built_in, debug_proxy_port=debug_port,
                                        visible=args.reads))
        if args.route in ('http', 'file'):
            await verify_form(child, http + '/mcp', channel, args.route)
        elif built_in:
            await ready(port, child)
            # The TCP listener can open before the 1C event handler is ready.
            # Poll only health. A failed tool call must never be replayed.
            async with httpx.AsyncClient(trust_env=False, timeout=5) as check:
                for _ in range(30):
                    response = await check.get(http + '/health')
                    if response.status_code == 200:
                        break
                    if response.status_code != 503:
                        response.raise_for_status()
                    await asyncio.sleep(.25)
                else:
                    raise TimeoutError('Embedded health ' + str(response.status_code)
                                       + ': ' + response.text[:80])
        else:
            await asyncio.sleep(6)
        if verify is not None:
            return await verify(endpoint, child.pid)
        results = []
        for transport in (streamablehttp_client, sse_client):
            result, has_items = await inspect(endpoint, args.probe, transport, debug_port is not None, args.legacy_debug,
                                   args.legacy_sse, args.reads)
            if args.baseline:
                before = json.loads((args.baseline / (transport.__name__ + '.json')).read_text(encoding='utf-8'))
                assert {k: v for k, v in result.items() if k != 'catalog_probe'} == before
            results.append({k: v for k, v in result.items() if not (args.legacy_sse or args.legacy_debug) or k not in DEBUG | MEASURE})
            (folder / (transport.__name__ + '.json')).write_text(
                json.dumps(result, ensure_ascii=False, sort_keys=True), encoding='utf-8')
        assert results[0] == results[1]
    if args.reads and args.route in ('http', 'file') and not args.probe:
        check_read_history(work, port, has_items=has_items)
    print('PASS', args.route, folder.name, flush=True)


async def ready(port, process):
    for _ in range(100):
        if process.poll() is not None:
            raise RuntimeError(f'Child exited: {process.returncode}')
        with socket.socket() as s:
            s.settimeout(.25)
            if not s.connect_ex(('127.0.0.1', port)):
                return
        await asyncio.sleep(.25)
    raise TimeoutError('Stand did not start')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('stand', type=Path)
    parser.add_argument('epf', type=Path)
    parser.add_argument('route', choices=('embedded', 'embedded-debug', 'http', 'file', 'python', 'python-file'))
    parser.add_argument('--exe', type=Path)
    parser.add_argument('--python-root', type=Path, default=ROOT)
    parser.add_argument('--reads', action='store_true', help='Check form reads on the isolated demo fixture')
    parser.add_argument('--probe', action='store_true')
    parser.add_argument('--legacy-debug', action='store_true', help='Expect a pre-profile component or proxy')
    parser.add_argument('--legacy-sse', action='store_true', help='Earlier form or component without SSE debug routing')
    parser.add_argument('--baseline', type=Path, help='Compare with an earlier normal run directory')
    asyncio.run(run(parser.parse_args()))
