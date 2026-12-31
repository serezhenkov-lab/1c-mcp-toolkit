"""Exercise channel-bound proxy reads through both MCP transports on loopback."""
import asyncio
import base64
from contextlib import ExitStack, asynccontextmanager
from datetime import timedelta
import json
import logging
import os
from pathlib import Path
import socket
import tempfile
import time
import unittest
from unittest.mock import patch

import httpx
from mcp import ClientSession
from mcp.client.sse import sse_client
from mcp.client.streamable_http import streamablehttp_client
import uvicorn

from onec_mcp_toolkit_proxy import server
from onec_mcp_toolkit_proxy.catalog import read_catalog
from onec_mcp_toolkit_proxy.channel_registry import channel_registry
from onec_mcp_toolkit_proxy.command_queue import channel_command_queue as queue
from onec_mcp_toolkit_proxy.consumer_registry import LEASE_SECONDS, consumer_registry
from onec_mcp_toolkit_proxy.operation_journal import OperationJournal


LOOKUP = 'get_operation_by_request_id'
STATUS = 'get_channel_status'
LIST = 'list_channels'


@asynccontextmanager
async def isolated_proxy():
    # A new SDK manager is required for every ASGI lifespan.
    with ExitStack() as stack:
        stack.callback(logging.disable, logging.root.manager.disable)
        logging.disable(max(logging.root.manager.disable, logging.INFO))
        root = stack.enter_context(tempfile.TemporaryDirectory())
        store = OperationJournal(root)
        stack.callback(store.close)
        stack.enter_context(patch.dict(os.environ, {'OPERATION_JOURNAL_DIR': '', 'FILE_BRIDGE_ROOT': ''}))
        stack.enter_context(patch.object(consumer_registry, 'consumers', {}))
        stack.enter_context(patch.object(channel_registry, '_sessions', {}))
        stack.enter_context(patch.object(queue, '_journal', store))
        stack.enter_context(patch.object(queue, '_channels', {}))
        stack.enter_context(patch.object(queue, '_command_index', {}))
        stack.enter_context(patch.object(server.mcp_server, '_session_manager', None))
        stack.enter_context(patch.object(server, 'streamable_app', server.McpRequestIdMiddleware(
            server.mcp_server.streamable_http_app())))
        sock = stack.enter_context(socket.socket())
        sock.bind(('127.0.0.1', 0))
        service = uvicorn.Server(uvicorn.Config(server.app, log_config=None, access_log=False,
                                                http='h11', ws='none', lifespan='on'))
        task = asyncio.create_task(service.serve(sockets=[sock]))
        try:
            for _ in range(500):
                if service.started:
                    break
                if task.done():
                    await task
                    raise RuntimeError('Local proxy stopped during startup')
                await asyncio.sleep(.01)
            else:
                raise TimeoutError('Local proxy did not start')
            yield 'http://127.0.0.1:' + str(sock.getsockname()[1]), store, channel_registry._sessions
        finally:
            service.should_exit = True
            await asyncio.wait_for(task, 10)


@asynccontextmanager
async def connect(transport, url, channel):
    async with transport(f'{url}/mcp?channel={channel}') as streams:
        async with ClientSession(*streams[:2], read_timeout_seconds=timedelta(seconds=6)) as client:
            await client.initialize()
            yield client


class ProxyLocalToolsTests(unittest.IsolatedAsyncioTestCase):
    async def test_sse_reader_closed_on_disconnect(self):
        from onec_mcp_toolkit_proxy import channel_sse_transport as sse

        readers = []
        transport = sse.ChannelAwareSseTransport('/mcp/message')

        def response(*, content, data_sender_callable):
            readers.append(content)

            async def disconnected(scope, receive, send):
                # Disconnect before EventSourceResponse can consume the stream.
                async with sse.anyio.create_task_group() as group:
                    group.start_soon(data_sender_callable)
                    await content.receive()
                    group.cancel_scope.cancel()

            return disconnected

        with patch.object(sse, 'EventSourceResponse', response):
            async with transport.connect_sse({'type': 'http'}, None, None) as (incoming, outgoing):
                async with incoming, outgoing:
                    async for _ in incoming:
                        self.fail('unexpected job on disconnected stream')
        self.assertEqual(transport._read_stream_writers, {})
        self.assertEqual(readers[0].statistics().open_receive_streams, 0)

    async def call(self, client, name, **arguments):
        reply = await client.call_tool(name, arguments)
        self.assertFalse(reply.isError, reply.content)
        return reply.structuredContent['result']

    async def host_exchange(self, client, host, name, args, expected):
        # Only the 1C executor is simulated. The SDK, host lease, poll,
        # pending queue, result verification and MCP conversion are real.
        pending = asyncio.create_task(self.call(client, name, **args))
        try:
            response = await host.get('/1c/host/poll?channel=server&timeout=3')
            self.assertEqual(response.status_code, 200, name)
            job = response.json()
            self.assertEqual(job['tool'], name)
            self.assertEqual(job['lease'], host.headers['X-MCP-Host-Lease'])
            self.assertEqual({key: job['params'][key] for key in args}, args)
            body = {'id': job['id'], **expected}
            if name == 'get_object_by_link' and expected['success']:
                body['schema'] = {'not_public_for_host': True}
            endpoint = '/1c/result?channel=server'
            if name == 'execute_query':
                wrong = await host.post(endpoint, headers={'X-MCP-Host-Lease': 'other'}, json=body)
                self.assertEqual(wrong.status_code, 409)
                self.assertFalse(pending.done())
            self.assertEqual((await host.post(endpoint, json=body)).status_code, 200)
            self.assertEqual(await pending, expected)
            return job['id']
        finally:
            if not pending.done():
                pending.cancel()
            await asyncio.gather(pending, return_exceptions=True)

    async def test_server_host_catalog_and_dispatch(self):
        ref = {'_objectRef': True, 'ТипОбъекта': 'СправочникСсылка.Контрагенты',
               'УникальныйИдентификатор': 'b606add3-6ded-4a0a-a452-0390001d3648'}
        link = 'e1cib/data/Справочник.Контрагенты?ref=' + '1' * 32
        examples = {
            'execute_query': ({'query': 'ВЫБРАТЬ 42 КАК Ответ'}, [{'Ответ': 42}]),
            'execute_code': ({'code': 'Результат = 42;', 'execution_context': 'server'}, 42),
            'get_metadata': ({'name_mask': 'Контрагенты'}, [{'name': 'Контрагенты'}]),
            'get_event_log': ({'levels': ['Error']}, [{'level': 'Error'}]),
            'get_object_by_link': ({'link': link}, ref),
            'get_link_of_object': ({'object_description': ref}, link),
            'find_references_to_object': ({'target_object_description': ref, 'search_scope': ['documents']},
                                          {'coverage': 'partial', 'truncated': True, 'hits': []}),
            'get_access_rights': ({'metadata_object': 'Справочник.Контрагенты'}, {'read': True}),
            'get_bsl_syntax_help': ({'keywords': ['Строка']}, [{'name': 'Строка'}]),
        }
        registration = {'version': 1, 'finalization_owner': 'proxy', 'base': 'demo', 'registration': 'test',
                        'instance': 'worker', 'epoch': 'epoch', 'user': '', 'tools': list(examples)}
        schemas = {}
        async with isolated_proxy() as (url, store, sessions), httpx.AsyncClient(base_url=url, trust_env=False) as host:
            for transport in (streamablehttp_client, sse_client):
                response = await host.post('/1c/host/register?channel=server', json=registration)
                self.assertEqual(response.status_code, 200)
                host.headers['X-MCP-Host-Lease'] = response.json()['lease']
                async with connect(transport, url, 'server') as client:
                    published = (await client.list_tools()).tools
                    self.assertCountEqual([tool.name for tool in published], list(examples))
                    inputs = {tool.name: tool.inputSchema for tool in published}
                    self.assertEqual(inputs['execute_code']['properties']['execution_context']['enum'], ['server'])
                    schemas[transport.__name__] = inputs
                    denied = await self.call(client, 'execute_code', code='Результат = 42;', execution_context='client')
                    self.assertFalse(denied['success'])
                    self.assertEqual((await host.get('/1c/host/poll?channel=server&timeout=0')).status_code, 204)
                    delivered = set()
                    with patch.object(server.settings, 'response_format', 'json'):
                        for name, (args, data) in examples.items():
                            for reply in ({'success': True, 'data': data, 'error': None},
                                          {'success': False, 'data': None, 'error': 'declined'}):
                                delivered.add(await self.host_exchange(client, host, name, args, reply))
                    self.assertEqual(len(delivered), 2 * len(examples))
                    self.assertEqual((await host.get('/1c/host/poll?channel=server&timeout=0')).status_code, 204)
                    self.assertEqual((await host.post('/1c/host/release?channel=server')).status_code, 200)
                    for name, (args, _) in examples.items():
                        self.assertEqual(await self.call(client, name, **args), {'success': False, 'error': 'consumer_changed'})
                    self.assertEqual((await client.list_tools()).tools, [])
                    self.assertEqual(queue._command_index, {})
            self.assertEqual(store.db.execute('SELECT COUNT(*) FROM operations').fetchone()[0], 0)
        self.assertEqual(sessions, {})
        self.assertEqual(schemas['streamablehttp_client'], schemas['sse_client'])
        if directory := os.environ.get('TOOLKIT_PYTHON_HOST_SCHEMA_DIR'):
            root = Path(directory)
            root.mkdir(parents=True, exist_ok=True)
            for protocol, inputs in schemas.items():
                (root / (protocol + '.json')).write_text(
                    json.dumps(inputs, ensure_ascii=False, sort_keys=True), encoding='utf-8')

    async def test_session_scoped_reads(self):
        async with isolated_proxy() as (url, store, sessions):
            key = 'Ю' * 128
            ids = {}
            for channel in ('alpha', 'foreign', 'default'):
                identifier, _ = store.reserve(channel, key, 'execute_code', {'code': 'private-code'})
                ids[channel] = identifier
                store.transition(identifier, 'running')
                store.finish(identifier, {'success': True, 'data': channel})
            pending, _ = store.reserve('alpha', 'pending', 'execute_code', {})
            store.transition(pending, 'awaiting_approval')
            store.reserve('foreign', 'other', 'execute_code', {})
            expired, _ = store.reserve('alpha', 'old', 'execute_code', {})
            store.transition(expired, 'running')
            store.finish(expired, {'success': True, 'data': 'expired-data'})
            with store.db:
                store.db.execute('UPDATE operations SET expires=0 WHERE id=?', (expired,))
            store.db.execute('PRAGMA query_only=ON')
            changes = store.db.total_changes
            consumer_registry.bind('files', 'file')
            consumer_registry.bind('hidden', 'server_host')
            async with httpx.AsyncClient(base_url=url, trust_env=False) as http:
                details = {'enabled': True, 'platform_version': '8.3.21.5', 'approval_mode': 'ask',
                           'base': 'private-base'}
                header = base64.b64encode(json.dumps(details).encode()).decode()
                response = await http.get('/1c/poll?channel=alpha&timeout=0', headers={'x-toolkit-connection': header})
                self.assertEqual(response.status_code, 204)
                for suffix in ('?channel=bad!', '?channel=alpha&channel=foreign'):
                    self.assertEqual((await http.post('/mcp' + suffix)).status_code, 400)
                    self.assertEqual((await http.get('/mcp' + suffix, headers={'Accept': 'text/event-stream'})).status_code, 400)
            owner = consumer_registry.consumers['alpha']
            seen = owner.last_seen_monotonic
            # The simulated 1C consumer never announces the diagnostic capabilities.
            catalog = {entry['name']: entry for entry in read_catalog() if entry['scope'] != 'diagnostic'}
            for transport in (streamablehttp_client, sse_client):
                with self.subTest(transport=transport.__name__):
                    async with connect(transport, url, 'alpha') as client:
                        tools = {tool.name: tool for tool in (await client.list_tools()).tools}
                        self.assertEqual(set(tools), set(catalog) | {LOOKUP, STATUS, LIST})
                        self.assertEqual(tools[LOOKUP].inputSchema, {
                            'type': 'object', 'required': ['request_id'], 'additionalProperties': False,
                            'properties': {'request_id': catalog['execute_code_operation']['inputSchema']['properties']['request_id']},
                        })
                        self.assertEqual(tools[LOOKUP].outputSchema, tools['get_operation'].outputSchema)
                        for name in (STATUS, LIST):
                            self.assertEqual(tools[name].inputSchema, {'type': 'object', 'properties': {}, 'additionalProperties': False})
                            self.assertEqual(await self.call(client, name, channel='foreign'),
                                             {'success': False, 'error': 'invalid_params'})
                        for request_id, identifier in ((key, ids['alpha']), ('pending', pending), ('old', expired)):
                            receipt = await self.call(client, LOOKUP, request_id=request_id)
                            self.assertEqual(receipt, await self.call(client, 'get_operation', operation_id=identifier))
                            self.assertNotIn('expired-data', str(receipt))
                            self.assertNotIn('private-code', str(receipt))
                        self.assertEqual((await self.call(client, LOOKUP, request_id=key))['result']['data'], 'alpha')
                        for invalid in ({}, {'request_id': ''}, {'request_id': key + 'x'}, {'request_id': True},
                                        {'request_id': None}, {'request_id': 1}):
                            self.assertEqual(await self.call(client, LOOKUP, **invalid),
                                             {'success': False, 'error': 'invalid_request_id'})
                        self.assertEqual(await self.call(client, LOOKUP, request_id=key, channel='foreign'),
                                         {'success': False, 'error': 'invalid_params'})
                        self.assertEqual(await self.call(client, LOOKUP, request_id='other'),
                                         {'success': False, 'error': 'operation_not_found'})
                        with patch.object(queue, '_journal', None):
                            self.assertEqual(await self.call(client, LOOKUP, request_id=key),
                                             {'success': False, 'error': 'operation_store_unavailable'})
                        status = await self.call(client, STATUS)
                        listing = await self.call(client, LIST)
                        self.assertEqual(status['channel'], 'alpha')
                        self.assertEqual(status['transport'], 'http')
                        self.assertEqual(status['presence']['state'], 'fresh')
                        self.assertEqual(status['readiness'], 'ready')
                        self.assertIsNone(status['session_count'])
                        self.assertEqual(status['queued_count'], 0)
                        self.assertEqual(listing['groups'], [])
                        self.assertEqual(listing['channel_count'], 1)
                        self.assertEqual(listing['ungrouped'][0]['name'], 'alpha')
                        for secret in ('private-base', 'foreign', 'files', 'hidden', owner.lease, key, ids['alpha']):
                            self.assertNotIn(secret, str((status, listing)))
                        self.assertEqual(owner.last_seen_monotonic, seen)
                        with patch.object(owner, 'last_seen_monotonic', time.monotonic() - LEASE_SECONDS - 1):
                            stale = await self.call(client, STATUS)
                            self.assertEqual(stale['presence']['state'], 'stale')
                            self.assertEqual(stale['readiness'], 'disconnected')
                    async with connect(transport, url, 'foreign') as client:
                        self.assertEqual((await self.call(client, LOOKUP, request_id=key))['operation_id'], ids['foreign'])
                        self.assertEqual((await self.call(client, LIST))['channel_count'], 0)
                    async with connect(transport, url, 'files') as client:
                        status = await self.call(client, STATUS)
                        self.assertEqual(status['transport'], 'file')
                        self.assertEqual(status['presence']['state'], 'unknown')
                        self.assertEqual(status['readiness'], 'unknown')
                        self.assertEqual((await self.call(client, LIST))['ungrouped'][0]['name'], 'files')
                    async with connect(transport, url, 'hidden') as client:
                        for name, args in ((LOOKUP, {'request_id': key}), (STATUS, {}), (LIST, {})):
                            self.assertEqual(await self.call(client, name, **args), {'success': False, 'error': 'tool_unavailable'})
                        self.assertFalse({LOOKUP, STATUS, LIST} & {tool.name for tool in (await client.list_tools()).tools})
            self.assertEqual(store.db.total_changes, changes)
            self.assertEqual(queue._command_index, {})
        # SSE unregisters on disconnect; wait for the ASGI lifespan to end.
        self.assertEqual(sessions, {})
