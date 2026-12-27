"""Exercise real Python MCP transports with a simulated 1C form or Go upstream."""
import asyncio
from contextlib import asynccontextmanager, closing
from functools import partial
from hashlib import sha256
import json
import logging
import os
from pathlib import Path
import secrets
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch
from uuid import UUID, uuid4

import anyio
import httpx
from mcp.client.sse import sse_client
from mcp.client.streamable_http import streamablehttp_client

from onec_mcp_toolkit_proxy import server
from onec_mcp_toolkit_proxy.command_queue import channel_command_queue as queue
from onec_mcp_toolkit_proxy.file_transport import write_json
from onec_mcp_toolkit_proxy.file_runtime import file_runtime as runtime
from onec_mcp_toolkit_proxy.go_debug import gateway, Session, PROFILE_KEY, PROTOCOL
from onec_mcp_toolkit_proxy.operation_journal import OperationJournal

if __package__:
    from .test_proxy_local_tools import connect, isolated_proxy
else:
    from test_proxy_local_tools import connect, isolated_proxy


CHANNEL = 'native'


def form_examples():
    ref = {'_objectRef': True, 'ТипОбъекта': 'Справочник.Номенклатура',
           'УникальныйИдентификатор': '7adae8e8-d149-49bb-a85c-2160b23f3062'}
    link = 'e1cib/data/Справочник.Номенклатура?ref=7adae8e8d14949bba85c2160b23f3062'
    # Arguments, additional parameters delivered to 1C, simulated result.
    return {
        'execute_query': ({'query': 'ВЫБРАТЬ 42 КАК Ответ'}, {'params': {}, 'limit': 100, 'include_schema': False},
                          {'count': 1, 'data': [{'Ответ': 42}], 'has_more': True}),
        'get_metadata': ({}, {'offset': 0, 'limit': 100},
                         {'data': [{'name': 'Номенклатура'}], 'truncated': True, 'next_offset': 1}),
        'get_event_log': ({'levels': ['Error']}, {'limit': 100, 'same_second_offset': 0},
                          {'data': [{'level': 'Error'}], 'next_same_second_offset': 1}),
        'get_object_by_link': ({'link': link}, {}, {'data': ref}),
        'get_link_of_object': ({'object_description': ref}, {}, {'data': link}),
        'find_references_to_object': (
            {'target_object_description': ref, 'search_scope': ['catalogs']},
            {'limit_hits': 200, 'limit_per_meta': 20, 'timeout_budget_sec': 30},
            {'data': {'coverage': 'partial', 'truncated': True, 'hits': [], 'candidates_not_checked': 2}}),
        'get_access_rights': ({'metadata_object': 'Справочник.Номенклатура'}, {},
                              {'data': {'Read': True, 'Delete': False}}),
        'get_bsl_syntax_help': ({'keywords': ['Структура']}, {'match': 'all', 'limit': 100, 'offset': 0, 'content_page': 1},
                                {'data': {'keyword': 'Структура', 'next_page': 2}}),
        'get_screenshot': ({'target': 'toolkit'}, {'scale_percent': 100, 'show_grid': False},
                           {'image_base64': 'UE5H', 'mime_type': 'image/png', 'window_rect': {'x': 3},
                            'overlays': [], 'capture_complete': False, 'overlay_failures': 2}),
        'execute_code': ({'execution_context': 'server', 'code': 'Результат = 40 + 2;'}, {}, {'data': 42}),
        'set_approval_mode': ({'mode': 'ask'}, {}, {'data': {'previous_mode': 'deny', 'mode': 'ask'}}),
        'close_1c_session': ({}, {}, {'data': {'status': 'closing'}}),
        'restart_1c_session': ({}, {}, {'data': {'status': 'restarting'}}),
    }


class NativeParityTests(unittest.TestCase):
    def test_native_operation_handoffs(self):
        # A fresh queue and transport for each registration. Only the journal
        # survives. The one channel must never be bound to both routes at once.
        with TemporaryDirectory() as root:
            asyncio.run(self.handoffs(Path(root)))

    @asynccontextmanager
    async def proxy(self, root, route):
        files = root / 'exchange' / CHANNEL if route == 'file' else None
        with (patch.dict(os.environ, {'TOOLKIT_GO_DEBUG_CHANNELS': ''}),
              patch.object(server, 'configured_channels', return_value=[CHANNEL] if files else []),
              patch.object(server, 'file_runtime', side_effect=lambda channels, _: runtime(channels, root / 'exchange')),
              patch.object(server.settings, 'response_format', 'json'),
              closing(OperationJournal(root / 'journal')) as store):
            async with isolated_proxy() as (url, _, _), httpx.AsyncClient(base_url=url, trust_env=False) as host:
                with patch.object(queue, '_journal', store):
                    await self.idle(host, files)
                    yield url, host, files, store
            self.assertFalse(list((root / 'exchange').glob('*/*/session.json')))

    async def handoffs(self, root):
        saved = {}
        for step, route in enumerate(('http', 'file', 'http')):
            async with self.proxy(root, route) as (url, host, files, store):
                for transport in (streamablehttp_client, sse_client):
                    async with connect(transport, url, CHANNEL) as client:
                        await self.check_receipts(client, host, files, store, saved, route, transport, step < 2)
        self.assertEqual(len({receipt['operation_id'] for _, receipt in saved.values()}), 4)

    async def check_receipts(self, client, host, files, store, saved, route, transport, submit):
        async def call(name, **args):
            reply = await client.call_tool(name, args)
            self.assertFalse(reply.isError, reply.content)
            return reply.structuredContent['result']

        status = await call('get_channel_status')
        self.assertEqual((status['channel'], status['transport']), (CHANNEL, route))
        listing = await call('list_channels')
        self.assertEqual(listing['channel_count'], 1)
        self.assertEqual(listing['ungrouped'][0]['name'], CHANNEL)
        if submit:
            key = f'{route}-{transport.__name__}'
            args = {'request_id': key, 'code': 'Результат = 40 + 2;', 'wait_timeout_ms': 4000}
            receipt = await self.exchange(host, client, files, 'execute_code_operation', args, {},
                                          {'success': True, 'data': 42})
            saved[key] = (args, receipt)
        changes, issued = store.db.total_changes, queue._command_index.copy()
        for key, (args, receipt) in saved.items():
            self.assertEqual(await call('get_operation', operation_id=receipt['operation_id']), receipt)
            self.assertEqual(await call('get_operation_by_request_id', request_id=key), receipt)
            self.assertEqual(await call('execute_code_operation', **args), receipt)
            self.assertEqual(await call('execute_code_operation', request_id=key, code='Результат = 43;'),
                             {'success': False, 'error': 'request_conflict'})
        self.assertEqual(store.db.total_changes, changes)
        self.assertEqual(queue._command_index, issued)
        await self.idle(host, files)

    def test_native_transports(self):
        with TemporaryDirectory() as root:
            asyncio.run(self.exercise(Path(root)))

    async def exercise(self, root):
        examples = form_examples()
        names = set(examples) | {'get_operation', 'get_operation_by_request_id', 'execute_code_operation',
                                 'list_channels', 'get_channel_status'}
        jobs = set()
        for route in ('http', 'file'):
            async with self.proxy(root, route) as (url, host, files, _):
                for transport in (streamablehttp_client, sse_client):
                    async with connect(transport, url, CHANNEL) as client:
                        self.assertCountEqual([tool.name for tool in (await client.list_tools()).tools], names)
                        for name, (args, defaults, result) in examples.items():
                            for success in (True, False):
                                expected = {'success': True, **result} if success else {
                                    'success': False, 'error': 'declined-' + name}
                                with self.subTest(route=route, protocol=transport.__name__, name=name, ok=success):
                                    job_id = await self.exchange(host, client, files, name, args, defaults, expected)
                                    self.assertNotIn(job_id, jobs)
                                    jobs.add(job_id)
                    await self.idle(host, files)
        self.assertEqual(len(jobs), len(examples) * 2 * 2 * 2)

    async def idle(self, host, files):
        poll = await host.get(f'/1c/poll?channel={CHANNEL}&timeout=0')
        self.assertEqual(poll.status_code, 409 if files else 204)
        if files is not None:
            self.assertFalse(list(files.glob('*/*.request.json')))
            self.assertFalse(list(files.glob('*/*.running')))
            self.assertFalse(list(files.glob('*/*.response.json')))

    async def exchange(self, host, client, files, name, args, defaults, expected):
        pending = asyncio.create_task(client.call_tool(name, args))
        try:
            with anyio.fail_after(5):
                while True:
                    if pending.done():
                        self.fail(f'No delivery for {name}: {await pending}')
                    if files is not None:
                        paths = list(files.glob('*/*.request.json'))
                        if paths:
                            self.assertEqual(len(paths), 1)
                            path = paths[0]
                            job = json.loads(path.read_text(encoding='utf-8-sig'))
                            self.assertEqual(job['channel'], files.name)
                            break
                    else:
                        response = await host.get(f'/1c/poll?channel={CHANNEL}&timeout=0')
                        if response.status_code == 200:
                            job = response.json()
                            break
                        self.assertEqual(response.status_code, 204)
                    await asyncio.sleep(.01)
            self.assertEqual(str(UUID(job['id'])), job['id'])
            if name == 'execute_code_operation':
                self.assertEqual(job['tool'], 'execute_code')
                self.assertEqual(job['params'], {'code': args['code'], 'execution_context': 'server'})
                self.assertEqual(job['lifecycle_version'], 1)
            else:
                self.assertEqual(job['tool'], name)
                self.assertEqual(job['params'], {**args, **defaults})
            body = {'id': job['id'], **expected}
            if files is not None:
                self.assertEqual(path.name, job['id'] + '.request.json')
                path.rename(path.with_name(job['id'] + '.running'))
                write_json(path.with_name(job['id'] + '.response.json'), body)
            else:
                await self.idle(host, None)
                response = await host.post(f'/1c/result?channel={CHANNEL}', json=body)
                self.assertEqual(response.status_code, 200, response.text)
            reply = await pending
            self.assertFalse(reply.isError, reply.content)
            if name == 'execute_code_operation':
                receipt = reply.structuredContent['result']
                self.assertEqual(receipt['operation_id'], job['id'])
                self.assertEqual(receipt['request_id'], args['request_id'])
                self.assertEqual((receipt['success'], receipt['status'], receipt['execution_outcome'],
                                  receipt['delivery_status'], receipt['result_available']),
                                 (True, 'succeeded', 'succeeded', 'stored', True))
                self.assertEqual(receipt['result']['data'], 42)
                return receipt
            if name == 'get_screenshot' and expected['success']:
                image, rect, layers = reply.content
                self.assertEqual((image.mimeType, image.data), ('image/png', 'UE5H'))
                self.assertEqual(json.loads(rect.text), {'x': 3})
                self.assertEqual(json.loads(layers.text), {'overlays': [], 'capture_complete': False, 'overlay_failures': 2})
            else:
                # The HTTP endpoint emits explicit null fields. The file bridge omits them.
                result = reply.structuredContent['result']
                self.assertEqual({k: v for k, v in result.items() if v is not None}, expected)
            return job['id']
        finally:
            if not pending.done():
                pending.cancel()
            await asyncio.gather(pending, return_exceptions=True)


class ForwardingParityTests(unittest.TestCase):
    """Keep both downstream SDKs, auth checks and Python session management.

    The Go boundary records the exact command and returns a tagged response.
    No upstream side effect or execution in 1C is implied by these counts.
    """

    def test_gateway_transports(self):
        # Direct calls to hidden names are intentional. Avoid a warning for each.
        logger = logging.getLogger('mcp.server.lowlevel.server')
        self.addCleanup(logger.setLevel, logger.level)
        logger.setLevel(logging.ERROR)
        asyncio.run(self.forwarding())

    async def forwarding(self):
        key = secrets.token_hex(32)
        database = 'a' * 64
        config = {CHANNEL: {'port': 6010, 'database_id': database, 'key_sha256': sha256(key.encode()).hexdigest()}}
        self.status = dict(channel=CHANNEL, success=True, database_id=database, registration='dynamic',
                           instances=[dict(instance=str(uuid4()), fresh=True)],
                           session_count=1, presence=dict(state='fresh'))
        self.calls = []
        self.rejected = 0
        self.debug = {'debug_' + name for name in (
            'status attach set_breakpoint wait_for_stop get_call_stack get_variables continue clear_breakpoint detach'
        ).split()}
        self.measure = {'debug_measure_' + name for name in (
            'start stop results clear list compare extend recover pin delete'
        ).split()}

        def local(binding):
            return Session(binding, transport=httpx.MockTransport(self.upstream))

        with (patch.dict(os.environ, {'TOOLKIT_GO_DEBUG_CHANNELS': json.dumps(config)}),
              patch.object(gateway, 'bindings', {}), patch.object(gateway, 'sessions', {}),
              patch('onec_mcp_toolkit_proxy.go_debug.Session', side_effect=local)):
            async with isolated_proxy() as (url, _, _):
                for route in ('http', 'file'):
                    self.status.update(transport=route, current_transport=route)
                    for transport in (streamablehttp_client, sse_client):
                        with self.subTest(route=route, transport=transport.__name__):
                            bound = partial(transport, headers={PROFILE_KEY: key})
                            async with connect(bound, url, CHANNEL) as client:
                                await self.forward_once(client, route)
        self.assertEqual(len(self.calls), (18 + 19) * 2 * 2)
        self.assertEqual(self.rejected, 2 * (19 + 10 + 3 + 19 + 10))

    async def forward_once(self, client, route):
        self.examples = {name: args for name, (args, _, _) in form_examples().items()}
        self.examples.update(get_channel_status={}, list_channels={},
                             execute_code_operation={'request_id': 'qa', 'code': 'Результат = 42;'},
                             get_operation={'operation_id': str(uuid4())}, get_operation_by_request_id={'request_id': 'qa'})
        if route == 'file':
            self.examples['request_clock_probe'] = {}
        base = set(self.examples)
        self.assertEqual(len(base), 19 if route == 'file' else 18)
        self.assertEqual((len(self.debug), len(self.measure)), (9, 10))
        before = len(self.calls)
        for target, store, visible in ((False, False, base), (True, False, base | self.debug),
                                       (True, True, base | self.debug | self.measure)):
            self.status.update(debug_target_bound=target, debug_profile_key_bound=store)
            self.assertCountEqual([tool.name for tool in (await client.list_tools()).tools], visible)
            for name in sorted((self.debug | self.measure | {'request_clock_probe'}) - visible):
                self.assertTrue((await client.call_tool(name, {})).isError, name)
                self.rejected += 1
        self.assertEqual(len(self.calls), before)
        for name, args in self.examples.items():
            for failed in (False, True):
                self.failed = failed
                before = len(self.calls)
                reply = await client.call_tool(name, args)
                self.assertEqual(self.calls[before:], [{'name': name, 'arguments': args}])
                if name == 'list_channels':
                    self.assertEqual(reply.isError, failed)
                    if not failed:
                        self.assertEqual(reply.structuredContent['result']['channel_count'], 1)
                        self.assertNotIn('foreign', reply.model_dump_json())
                else:
                    self.assertFalse(reply.isError, (name, reply.content))
                    self.assertEqual(reply.structuredContent['result'], self.row)
                    self.assertEqual(json.loads(reply.content[0].text), self.row)

    def upstream(self, req):
        self.assertEqual(req.url.params, httpx.QueryParams(channel=CHANNEL))
        self.assertNotIn(PROFILE_KEY, req.headers)
        if req.url.path == '/1c/status':
            return httpx.Response(200, json=self.status)
        if req.method == 'DELETE':
            return httpx.Response(200)
        body = json.loads(req.content)
        method, headers = body['method'], {}
        if method == 'initialize':
            result = {'protocolVersion': PROTOCOL}
            headers['Mcp-Session-Id'] = str(uuid4())
        elif method == 'notifications/initialized':
            return httpx.Response(202)
        elif method == 'tools/list':
            result = {'tools': [dict(name=name, inputSchema={'type': 'object'}) for name in
                                sorted(set(self.examples) | self.debug | self.measure)]}
        else:
            self.assertEqual(method, 'tools/call')
            self.calls.append(body['params'])
            name = body['params']['name']
            self.row = ({'success': False, 'error': 'declined-' + name} if self.failed else
                        {'success': True, 'data': {'tool': name, 'truncated': True}})
            if name == 'list_channels' and not self.failed:
                self.row.update(version=1, proxy_version='test', proxy_capabilities=[], ungrouped=[],
                                groups=[{'database_id': self.status['database_id'],
                                         'channels': [{'name': CHANNEL}, {'name': 'foreign'}]}])
            result = {'content': [{'type': 'text', 'text': json.dumps(self.row)}],
                      'structuredContent': {'result': self.row}}
        return httpx.Response(200, headers=headers, json={'jsonrpc': '2.0', 'id': body['id'], 'result': result})


if __name__ == '__main__':
    unittest.main()
