"""Explicit SDK test steps for a single isolated QA084 trial. Never accepts code or a URL from CLI."""
import argparse
import asyncio
import json
from pathlib import Path
import re
import uuid

from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client
from audit import require, read_only, check, wait_for_issue
from prepare import commands


async def execute(pc, mode, step):
    cfg = json.loads((pc / 'manifest.json').read_bytes())
    trial = cfg['trials'][mode]
    name, key = trial['channel'], trial['key']
    require(re.fullmatch('[a-f0-9]{32}', key) and name == f'test084-{key[:12]}-{mode}', 'Wrong test scope')
    messages = json.loads((pc / (mode+'.json')).read_bytes())
    args = messages['execute_code_operation']
    expected = commands(key, early=mode == 'early')
    if mode in ('saved','missing','disk') and messages != expected:
        expected = commands(key, coordinated='cutoff084.flag' in args['code'])
    if mode == 'disk':
        expected['execute_query'].pop('request_id')
    require(messages == expected, 'The input does not match the test program')
    port = int(cfg['port'])
    require(1024 <= port <= 65535, 'Invalid port')
    path = pc / 'state'
    headers = {}
    if mode != 'disk':
        path /= 'rdp'
    db = read_only(path / 'operations.sqlite3')
    if mode != 'disk':
        owner = db.execute('SELECT p.id,b.binding FROM dvc_profile p CROSS JOIN dvc_binding b '
                           'WHERE p.singleton=1 AND b.name=? COLLATE BINARY AND b.bound=1', (name,)).fetchone()
        require(owner and all(str(uuid.UUID(k)) == k for k in owner), 'Missing test binding')
        secret = (path / f'mcp-{owner[0]}-{owner[1]}.token').read_text()
        headers['Authorization'] = 'Bearer ' + secret
    old = db.execute('SELECT id FROM operations WHERE channel=? AND request_key=?', (name, key)).fetchone()
    db.close()
    lookup = 'get_operation_by_request_id'
    if mode == 'disk' and old:
        # The file transport exposes lookup by ID. A replay still uses the original request key.
        lookup = 'get_operation'
        messages[lookup] = {'operation_id': old[0]}
    async with streamablehttp_client(f'http://127.0.0.1:{port}/mcp?channel={name}', headers=headers) as (r, w, _):
        async with ClientSession(r, w) as session:
            await session.initialize()

            async def call(tool):
                result = await session.call_tool(tool, messages.get(tool, {}))
                require(not result.isError and result.structuredContent, 'MCP error ' + tool)
                data = result.structuredContent['result']
                print(name, tool, {k: data[k] for k in ('status','reason','success','can_dispatch','transport',
                       'error_code','operation_id','execution_outcome','dispatch_reason') if k in data}, flush=True)
                return data

            status = await call('get_channel_status')
            if step == 'status':
                return
            if step == 'inspect':
                require(old, 'No original operation')
                found = await call(lookup)
                require(found['operation_id'] == old[0], 'Operation changed')
                return
            require(status.get('can_dispatch') and status.get('transport') == ('file' if mode == 'disk' else 'rdp_dvc'),
                    'Wrong channel or not ready')
            if step == 'submit':
                require(not old, 'Already issued, use inspect')
                answer = await call('execute_code_operation')
                require(answer['status'] in ('queued','running','awaiting_approval'), 'Request not accepted')
                if mode != 'disk':
                    await asyncio.to_thread(wait_for_issue, pc, mode)
                    check(pc, mode, 'armed', '')
                return
            require(old, 'Missing original operation')
            found = await call(lookup)
            require(found['operation_id'] == old[0], 'Wrong operation')
            require(found['status'] == {'early':'unknown','missing':'unknown','dialog':'rejected'}.get(mode,'succeeded'),
                    'Wrong outcome')
            if mode in ('early','missing'):
                require((pc / f'{mode}-reviewed.proof').is_file(), 'No reconciliation proof')
            repeat = await call('execute_code_operation')
            require(repeat['operation_id'] == old[0] and repeat['status'] == found['status'], 'Reissue mismatch')
            result = await call('execute_query')
            require(result.get('data') == [{'Контроль': 84}], 'Control query failed')
            print('Same operation. Fresh read returned 84.')


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('pc', type=Path)
    parser.add_argument('mode', choices=['early','dialog','saved','missing','disk'])
    parser.add_argument('step', choices=['status','inspect','submit','verify'])
    args = parser.parse_args()
    asyncio.run(execute(args.pc.resolve(), args.mode, args.step))
