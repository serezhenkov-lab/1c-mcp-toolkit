"""Real Python → GoProxy. Emulate only the terminal form, never start 1C."""
import argparse
import asyncio
import base64
from contextlib import AsyncExitStack, closing, ExitStack
from hashlib import sha256
import json
import os
from pathlib import Path
import secrets
import sqlite3
import subprocess
import sys
import tempfile
import time
from unittest.mock import patch
from uuid import UUID, uuid4

import anyio
import httpx

ROOT = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(ROOT), str(ROOT / 'go-proxy')]
from catalog_stand import free_port, ready
from local_file_stand import stop
from profile_runtime import call, session
from task094_parity import form_examples, isolated_proxy

CHANNEL = 'relay94'
QUERY = {'channel': CHANNEL}
LOCAL = ROOT / '.local'


def read(path):
    return json.loads(path.read_text(encoding='utf-8-sig'))


async def wait(path):
    with anyio.fail_after(10):
        while not path.is_file():
            await asyncio.sleep(.025)
    return read(path)


def publish(path, body):
    data = json.dumps(body, ensure_ascii=False).encode()
    temporary = path.with_suffix('.tmp')
    temporary.write_bytes(data)
    temporary.replace(path)
    return data


class Form:
    def __init__(self, http, work, database):
        self.http = http
        self.journal = work / 'journal' / 'operations.sqlite3'
        self.reg = work / 'exchange' / '.registration'
        self.root = self.reg / 'files' / CHANNEL
        self.database = database
        self.instance = str(uuid4())
        self.jobs = {}
        self.operations = []
        self.checked = 0

    def rows(self, sql, *params):
        with closing(sqlite3.connect(self.journal.as_uri() + '?mode=ro', uri=True)) as db:
            return db.execute(sql, params).fetchall()

    async def poll(self):
        response = await self.http.get('/1c/poll', params={**QUERY, 'timeout': 0, 'request_state_version': 1},
                                       headers=self.headers)
        assert response.status_code in (200, 204), response.text
        lease = response.headers['x-toolkit-lease']
        assert not self.lease or self.lease == lease
        self.lease = lease
        return response.json() if response.status_code == 200 else None

    async def register(self, transport):
        self.transport, self.attempt = transport, str(uuid4())
        self.lease = None
        if transport == 'http':
            self.headers = {'X-Toolkit-Instance': self.instance, 'X-Toolkit-Attempt': self.attempt,
                            'X-Toolkit-Database': self.database, 'X-Toolkit-Result-Lease': '1',
                            'X-Toolkit-Result-Receipt': '1'}
            assert await self.poll() is None
        else:
            probe = await wait(self.reg / 'probe.json')
            publish(self.reg / f'{self.attempt}.join.json', dict(
                version=1, attempt=self.attempt, channel=CHANNEL, database_id=self.database,
                instance=self.instance, probe=probe['id']))
            answer = await wait(self.reg / f'{self.attempt}.reply.json')
            assert answer['success'], answer.get('error')
            self.lease, self.epoch = answer['lease'], answer['epoch']
            self.directory = self.root / (await wait(self.root / 'current.json'))['session']
            self.seq = 0
            self.signal = asyncio.create_task(self.heartbeat())
        with anyio.fail_after(10):
            while True:
                row = (await self.http.get('/1c/status', params=QUERY)).json()
                if row.get('current_transport') == transport and row.get('session_count') == 1:
                    assert row['database_id'] == self.database and row['instances'][0]['instance'] == self.instance
                    break
                await asyncio.sleep(.05)
        print('registered', transport, flush=True)

    async def heartbeat(self):
        folder = self.root / 'presence'
        while True:
            probe = await wait(folder / 'probe.json')
            self.seq += 1
            now = time.time_ns() // 1_000_000 + 62135596800000
            stamp = dict(id=probe['clock_id'], session=self.directory.name, client=now, server=now)
            publish(folder / f'{self.instance}.json', dict(
                version=1, seq=self.seq, state='idle', session=self.directory.name, channel=CHANNEL,
                build='26.D26.P06', instance=self.instance, probe=probe['id'], clock=stamp,
                capabilities=['clock_probe', 'registration', 'presence', 'connection_diagnostics']))
            await asyncio.sleep(.18)

    async def leave(self):
        if self.transport == 'http':
            assert await self.poll() is None
            result = await self.http.post('/1c/disconnect', params=QUERY,
                                          headers={**self.headers, 'X-Toolkit-Lease': self.lease})
            assert result.headers['x-toolkit-release'] == 'released'
        else:
            with anyio.fail_after(10):
                while self.rows('SELECT count(*) FROM file_dispatch WHERE cleaned!=1 OR ack_reaped!=1') != [(0,)]:
                    await asyncio.sleep(.05)
            self.signal.cancel()
            try:
                await self.signal
            except asyncio.CancelledError:
                pass
            assert not list(self.directory.glob('*.request.json'))
            ident = str(uuid4())
            publish(self.reg / f'{ident}.leave.json', dict(
                version=1, epoch=self.epoch, request=ident, channel=CHANNEL,
                instance=self.instance, attempt=self.attempt, lease=self.lease))
            answer = await wait(self.reg / f'{ident}.reply.json')
            assert answer['state'] == 'released' and answer['lease'] == self.lease

    async def answer(self, name, args, data, pending=None):
        with anyio.fail_after(10):
            while True:
                if pending and pending.done():
                    raise AssertionError((name, 'premature response', await pending))
                if self.transport == 'http':
                    job = await self.poll()
                    if job:
                        break
                else:
                    files = list(self.directory.glob('*.request.json'))
                    if files:
                        assert len(files) == 1
                        path, = files
                        job = read(path)
                        assert job['channel'] == CHANNEL
                        break
                await asyncio.sleep(.015)
        ident = job['id']
        assert ident == str(UUID(ident)) and ident not in self.jobs
        assert job['tool'] == name and job['params'] == args, (name, args, job.get('tool'), job.get('params'))
        self.jobs[ident] = (self.transport, name)
        body = dict(id=ident, **data)
        if self.transport == 'http':
            reply = await self.http.post('/1c/result', params=QUERY, headers={'X-Toolkit-Lease': self.lease},
                                         json=body)
            assert reply.status_code == 200 and reply.json() == {'status': 'ok', 'success': True}
        else:
            prefix = self.directory / ident
            assert path == prefix.with_suffix('.request.json')
            path.rename(prefix.with_suffix('.running'))
            publish(prefix.with_suffix('.fence.json'), dict(
                version=1, channel=CHANNEL, session=self.directory.name, id=ident))
            data_bytes = publish(prefix.with_suffix('.response.json'), dict(**body, file_ack_version=1))
            ack_path = prefix.with_suffix('.ack.json')
            ack = await wait(ack_path)
            assert ack['id'] == ident and ack['channel'] == CHANNEL and ack['session'] == self.directory.name
            assert ack['version'] == 1 and ack['sha256'] == base64.b64encode(sha256(data_bytes).digest()).decode()
            ack_path.rename(prefix.with_suffix('.ack.received'))
        return ident

    async def verify_receipts(self, client):
        for ident, args, data in self.operations:
            for tool, params in [('get_operation', {'operation_id': ident}),
                                 ('get_operation_by_request_id', {'request_id': args['request_id']}),
                                 ('execute_code_operation', args)]:
                receipt = await call(client, tool, **params)
                assert receipt['operation_id'] == ident and receipt['request_id'] == args['request_id']
                assert receipt['status'] == receipt['execution_outcome'] == 'succeeded', receipt.get('status')
                assert receipt['success'] and receipt['result_available'] and receipt['result']['data'] == data
            conflict = await call(client, 'execute_code_operation', **dict(args, code='Результат = -1;'))
            assert conflict['error'] == 'request_conflict' and 'operation_id' not in conflict
            self.checked += 1

    async def exercise(self, client, protocol, repeat=False):
        examples = form_examples()
        local = {'execute_code_operation', 'get_operation', 'get_operation_by_request_id',
                 'get_channel_status', 'list_channels'}
        if self.transport == 'file':
            local.add('request_clock_probe')
        tools = (await client.list_tools()).tools
        assert {t.name for t in tools} == local | set(examples) and len(tools) == len(local) + 13
        assert (await call(client, 'get_channel_status'))['transport'] == self.transport
        assert (await call(client, 'list_channels'))['channel_count'] == 1
        await self.verify_receipts(client)
        if repeat:
            return
        if self.transport == 'file':
            status = await call(client, 'request_clock_probe')
            assert status['success'] and status['instances'][0]['clock']['client']['state'] == 'ok', status.get('error')
        for name, (args, defaults, result) in examples.items():
            task = asyncio.create_task(client.call_tool(name, args))
            body = {'success': True, **result}
            await self.answer(name, {**args, **defaults}, body, task)
            reply = await task
            assert not reply.isError, name
            if name == 'get_screenshot':
                image, rect, meta = reply.content
                assert image.data == result['image_base64'] and image.mimeType == 'image/png'
                assert json.loads(rect.text) == result['window_rect']
                assert json.loads(meta.text)['overlay_failures'] == 2
            else:
                assert reply.structuredContent['result'] == body, (name, reply.structuredContent)
            task = asyncio.create_task(client.call_tool(name, args))
            error = {'success': False, 'error': 'declined-' + name}
            await self.answer(name, {**args, **defaults}, error, task)
            reply = await task
            assert not reply.isError and reply.structuredContent['result'] == error, name
        job = dict(code=f'Результат = {len(self.operations) + 1};', execution_context='server')
        params = dict(**job, request_id=str(uuid4()), wait_timeout_ms=0)
        start = await call(client, 'execute_code_operation', **params)
        data = [{'Ответ': f'{self.transport}-{protocol}'}]
        ident = await self.answer('execute_code', job, {'success': True, 'data': data})
        assert start['operation_id'] == ident
        self.operations.append((ident, params, data))
        await self.verify_receipts(client)
        print(self.transport, protocol, len(tools), 'names checked, jobs:', len(self.jobs), flush=True)


async def main(exe):
    exe = exe.resolve(strict=True)
    if not __debug__ or not exe.is_relative_to(LOCAL) or exe.suffix.lower() != '.exe':
        raise ValueError('Use a local Go test build under .local with assertions enabled')
    work = Path(tempfile.mkdtemp(prefix='python-go-', dir=LOCAL))
    print('Stand', work.name, flush=True)
    port, key, database = free_port(), secrets.token_hex(32), secrets.token_hex(32)
    cfg = work / 'config.json'
    cfg.write_text(json.dumps({'port': port, 'channels': [], 'auto_register': True, 'monitor': {'enabled': False}}))
    journal = work / 'journal' / 'operations.sqlite3'
    with ExitStack() as stack:
        log = stack.enter_context((work / 'go.log').open('wb'))
        proxy = subprocess.Popen([exe, '-config', cfg, '-journal-copy', journal, '-exchange', work / 'exchange'],
                                 stdout=log, stderr=log, cwd=work, creationflags=subprocess.CREATE_NO_WINDOW,
                                 env=dict(os.environ, LOCALAPPDATA=str(work)))
        stack.callback(stop, proxy)
        await ready(port, proxy)
        binding = {CHANNEL: dict(port=port, key_sha256=sha256(key.encode()).hexdigest(), database_id=database)}
        stack.enter_context(patch.dict(os.environ, TOOLKIT_GO_DEBUG_CHANNELS=json.dumps(binding),
                                      NO_PROXY='localhost,127.0.0.1'))
        async with isolated_proxy() as (url, _, _), httpx.AsyncClient(
                base_url=f'http://127.0.0.1:{port}', trust_env=False) as http, AsyncExitStack() as connections:
            form = Form(http, work, database)
            stale = []
            for index, transport in enumerate(('http', 'file', 'http')):
                await form.register(transport)
                try:
                    for client in stale:
                        rejected = await client.call_tool('execute_query', {'query': 'ВЫБРАТЬ 0'})
                        assert rejected.isError and 'consumer_changed' in rejected.content[0].text
                    stale = []
                    for sse in (False, True):
                        client = await connections.enter_async_context(session(
                            f'{url}/mcp?channel={CHANNEL}', {'X-Toolkit-Profile-Key': key}, sse=sse))
                        stale.append(client)
                        await form.exercise(client, 'sse' if sse else 'stream', repeat=index == 2)
                finally:
                    await form.leave()
            assert len(form.jobs) == 108 and len(form.operations) == 4 and form.checked == 24
            assert form.rows('SELECT count(*) FROM operations') == [(4,)]
            assert form.rows('SELECT count(*) FROM file_dispatch WHERE cleaned=1 AND ack_reaped=1') == [(54,)]
            assert form.rows('SELECT count(*) FROM http_result_ack WHERE body_digest IS NOT NULL') == [(2,)]
            print('PASS 4 operations,', form.checked, 'receipt checks by ID/key + repeat/conflict, 108 deliveries',
                  'and 4 stale sessions rejected', flush=True)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--exe', type=Path, required=True)
    asyncio.run(main(parser.parse_args().exe))
