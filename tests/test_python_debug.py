"""Authorization and failure paths for opt-in Python → Go MCP sessions."""
import asyncio
from hashlib import sha256
import json
import os
import secrets
import unittest
from unittest.mock import patch
from uuid import uuid4

import httpx
from mcp.server.fastmcp.exceptions import ToolError
from starlette.requests import Request
from starlette.responses import Response

from onec_mcp_toolkit_proxy.channel_middleware import ChannelMiddleware
from onec_mcp_toolkit_proxy.channel_registry import channel_registry
from onec_mcp_toolkit_proxy.go_debug import Gateway, Session, PROFILE_KEY, PROTOCOL, bindings, gateway


class PythonDebugTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.key = secrets.token_hex(32)
        self.config = dict(port=6010, database_id='a' * 64, key_sha256=sha256(self.key.encode()).hexdigest())
        self.gate = Gateway()
        self.gate.bindings = bindings(json.dumps({'qa': self.config}), 6003, [])
        self.status = dict(channel='qa', success=True, database_id='a' * 64, transport='http',
                           registration='dynamic', instances=[dict(instance=str(uuid4()), fresh=True)],
                           session_count=1, presence=dict(state='fresh'), current_transport='http',
                           debug_target_bound=True, debug_profile_key_bound=True)
        self.invoked = []
        self.closed = []
        self.response_failure = False

    def upstream(self, req):
        self.assertEqual(req.url.host, '127.0.0.1')
        self.assertEqual(req.url.port, self.config['port'])
        self.assertEqual(req.url.params, httpx.QueryParams(channel='qa'))
        timeout = req.extensions['timeout']['read']
        if req.url.path == '/1c/status':
            self.assertEqual(timeout, 5)
            self.assertNotIn(PROFILE_KEY, req.headers)
            return httpx.Response(200, json=self.status)
        if req.method == 'DELETE':
            self.closed.append(req.headers['Mcp-Session-Id'])
            return httpx.Response(200)
        rpc = json.loads(req.content)
        method = rpc['method']
        self.assertEqual(timeout, 185 if method == 'tools/call' else 5)
        headers = {}
        if method == 'initialize':
            result = {'protocolVersion': PROTOCOL}
            headers = {'Mcp-Session-Id': str(uuid4())}
        elif method == 'notifications/initialized':
            return httpx.Response(202)
        elif method == 'tools/list':
            result = {'tools': [dict(name=name, inputSchema={'type': 'object', 'additionalProperties': False}) for name in
                                ['get_channel_status', 'list_channels', 'debug_attach', 'debug_continue',
                                 'debug_measure_list', 'debug_measure_stop', 'execute_query']]}
            result['tools'][5]['inputSchema']['properties'] = {'measurement_id': {'type': 'string', 'format': 'uuid'}}
        else:
            self.assertEqual(method, 'tools/call')
            name = rpc['params']['name']
            self.assertEqual(req.headers.get(PROFILE_KEY), self.key if name.startswith('debug_') else None)
            self.invoked.append((req.headers['Mcp-Session-Id'], name))
            if self.response_failure:
                raise httpx.ReadTimeout("response lost")
            row = {'success': True}
            if name == 'list_channels':
                row.update(version=1, proxy_version='test', proxy_capabilities=[], groups=[
                    dict(database_id='a' * 64, channels=[dict(name='qa'), dict(name='private')]),
                    dict(database_id='other', channels=[dict(name='hidden')])],
                           ungrouped=[dict(name='sensitive')])
            result = {'content': [{'type': 'text', 'text': json.dumps(row)}],
                      'structuredContent': {'result': row}}
        return httpx.Response(200, headers=headers, json={'jsonrpc': '2.0', 'id': rpc['id'], 'result': result})

    def connect(self):
        owner = Session(self.gate.bindings['qa'], transport=httpx.MockTransport(self.upstream))
        self.addAsyncCleanup(owner.close)
        return owner

    def test_explicit_config_no_conflicts_or_arbitrary_endpoints(self):
        self.assertFalse(bindings(None, 6003, []))
        for name in ('default', 'fIlE', 'qa&extra', '', 'c' * 65):
            with self.assertRaises(ValueError):
                bindings(json.dumps({name: self.config}), 6003, ['file'])
        for changes in (dict(port=6003), dict(port=True), dict(port=0), dict(port='80'),
                        dict(url='http://elsewhere'), dict(database_id='qa'), dict(key_sha256='short')):
            with self.assertRaises(ValueError):
                bindings(json.dumps({'qa': dict(self.config, **changes)}), 6003, [])
        for raw in ('{"qa":{},"qa":{}}', json.dumps({'qa': self.config, 'QA': self.config})):
            with self.assertRaises(ValueError):
                bindings(raw, 6003, [])

    def test_authenticate_before_sdk_and_require_exact_loopback(self):
        def allowed(keys, *, channel='qa', addr='127.0.0.1', host='127.0.0.1:6003', extra=()):
            scope = {'type': 'http', 'client': (addr, 9876), 'server': ('127.0.0.1', 6003), 'path': '/mcp',
                     'headers': [(b'host', host.encode()), *extra, *((PROFILE_KEY.encode(), k.encode()) for k in keys)]}
            return self.gate.authorize(scope, Request(scope), channel, None)
        self.assertTrue(allowed([self.key]))
        for keys in ([], [self.key, self.key], ['x'], ['a' * 64], [' ' + self.key]):
            self.assertFalse(allowed(keys))
        self.assertFalse(allowed([self.key], addr='192.0.2.10'))
        self.assertFalse(allowed([self.key], host='invalid.test'))
        self.assertFalse(allowed([self.key], extra=[(b'origin', b'http://invalid.test')]))
        self.assertFalse(allowed([self.key], channel='QA'))

    async def test_bound_session_cannot_change_channel_or_key(self):
        sid = uuid4().hex

        async def route(scope, receive, send):
            self.assertTrue(scope['go_debug'])
            self.assertEqual(scope['go_session'].binding.channel, 'qa')
            await Response(status_code=204)(scope, receive, send)

        async def check(path, query, *, valid=True, with_sid=False, verb='POST'):
            headers = [(b'host', b'127.0.0.1:6003')]
            if valid:
                headers.append((PROFILE_KEY.encode(), self.key.encode()))
            if with_sid:
                headers.append((b'mcp-session-id', sid.encode()))
            scope = {'type': 'http', 'client': ('127.0.0.1', 1234), 'server': ('127.0.0.1', 6003),
                     'headers': headers, 'path': path, 'method': verb, 'query_string': query.encode()}
            messages = []

            async def send(message):
                messages.append(message)

            await ChannelMiddleware(route)(scope, None, send)
            return messages[0]['status']

        with patch.object(channel_registry, '_sessions', {sid: 'qa'}), \
                patch.object(gateway, 'bindings', self.gate.bindings), patch.object(gateway, 'sessions', {}):
            self.assertEqual(await check('/1c/poll', 'channel=other&channel=qa'), 404)
            self.assertEqual(await check('/mcp', '', with_sid=True, valid=False), 404)
            self.assertEqual(await check('/mcp', 'channel=other', with_sid=True), 404)
            continuation = 'session_id=' + sid
            self.assertEqual(await check('/mcp/message', continuation, valid=False), 404)
            self.assertEqual(await check('/mcp/message', continuation + '&channel=other'), 404)
            self.assertEqual(await check('/mcp/message', continuation + '&session_id=other'), 404)
            self.assertFalse(gateway.sessions)
            self.assertEqual(await check('/mcp/message', continuation), 204)
            self.assertEqual(await check('/mcp', '', with_sid=True, verb='DELETE'), 204)
            self.assertFalse(gateway.sessions)

    async def test_stale_foreign_or_ambiguous_never_dispatched(self):
        for changed in (dict(database_id='b' * 64), dict(channel='other'), dict(registration='legacy'),
                        dict(instances=[]), dict(instances=self.status['instances'] * 2),
                        dict(session_count=2), dict(transport='file', current_transport='file'),
                        dict(instances=[dict(instance=str(uuid4()), fresh=True)])):
            old = self.status
            owner = self.connect()
            self.assertIn('debug_attach', await owner.tools())
            self.status = dict(old, **changed)
            with self.assertRaises(ToolError):
                await owner.call('debug_attach', {}, self.key)
            self.status = old
            with self.assertRaises(ToolError):
                await owner.call('debug_attach', {}, self.key)
        self.assertFalse(self.invoked)
        self.assertEqual(len(self.closed), 8)

    async def test_no_environment_proxy_or_redirect(self):
        requests = []

        def redirect(req):
            requests.append(req.url.host)
            return httpx.Response(307, headers={'location': 'http://outside.invalid/mcp'})

        with patch.dict(os.environ, {'HTTP_PROXY': 'http://127.0.0.1:1', 'NO_PROXY': ''}):
            owner = Session(self.gate.bindings['qa'], transport=httpx.MockTransport(redirect))
            self.assertFalse(owner.client.trust_env)
            self.assertFalse(owner.client.follow_redirects)
            with self.assertRaises(ToolError):
                await owner.call('debug_attach', {}, self.key)
            self.assertEqual(requests, ['127.0.0.1'])
            self.assertTrue(owner.closed)

    async def test_abrupt_sse_disconnect_during_command(self):
        from test_proxy_local_tools import isolated_proxy
        entered, release, deleted = asyncio.Event(), asyncio.Event(), asyncio.Event()

        async def handler(req):
            if req.method == 'DELETE':
                deleted.set()
            elif req.method == 'POST' and json.loads(req.content)['method'] == 'tools/call':
                entered.set()
                await release.wait()
            return self.upstream(req)

        def local(binding):
            return Session(binding, transport=httpx.MockTransport(handler))

        with patch.dict(os.environ, {'TOOLKIT_GO_DEBUG_CHANNELS': json.dumps({'qa': self.config})}), \
                patch.object(gateway, 'bindings', {}), patch.object(gateway, 'sessions', {}), \
                patch('onec_mcp_toolkit_proxy.go_debug.Session', side_effect=local):
            async with isolated_proxy() as (url, _, _), httpx.AsyncClient(
                    base_url=url, trust_env=False, headers={PROFILE_KEY: self.key}) as http:
                try:
                    async with http.stream('GET', '/mcp?channel=qa', headers={'Accept': 'text/event-stream'}) as stream:
                        self.assertEqual(stream.status_code, 200)
                        events = stream.aiter_lines()
                        endpoint = ''
                        async for line in events:
                            if line.startswith('data: '):
                                endpoint = line[6:]
                                break
                        self.assertTrue(endpoint.startswith('/mcp/message?session_id='))
                        for item in [
                            dict(id=1, method='initialize', params={
                                'protocolVersion': PROTOCOL, 'capabilities': {},
                                'clientInfo': {'name': 'isolated', 'version': '1'}}),
                            dict(method='notifications/initialized'),
                            dict(id=2, method='tools/call', params={'name': 'debug_continue', 'arguments': {}}),
                        ]:
                            reply = await http.post(endpoint, json={'jsonrpc': '2.0', **item})
                            self.assertEqual(reply.status_code, 202)
                        await asyncio.wait_for(entered.wait(), 4)
                    await asyncio.wait_for(deleted.wait(), 4)
                    self.assertFalse(gateway.sessions)
                finally:
                    release.set()

    async def test_stale_only_cleanup_for_existing_binding(self):
        active = self.connect()
        await active.tools()
        self.status.update(session_count=0, presence=dict(state='stale'), current_transport=None)
        self.status['instances'][0]['fresh'] = False
        self.status.pop('debug_profile_key_bound')
        self.status.pop('debug_target_bound')
        with self.assertRaises(ToolError):
            await self.connect().tools()
        for name in ('execute_query', 'debug_attach', 'debug_measure_list'):
            with self.assertRaises(ToolError):
                await active.call(name, {}, self.key)
        await active.call('debug_continue', {}, self.key)
        self.assertEqual([x[1] for x in self.invoked], ['debug_continue'])

    async def test_missing_proof_cannot_reach_legacy_history(self):
        self.status.update(transport='file', current_transport='file')
        self.status.pop('debug_profile_key_bound')
        active = self.connect()
        with self.assertRaises(ToolError):
            await active.call('debug_measure_list', {}, self.key)
        self.assertIn('debug_attach', await active.tools())
        self.status.pop('debug_target_bound')
        with self.assertRaises(ToolError):
            await active.call('debug_attach', {}, self.key)
        await active.call('execute_query', {}, self.key)
        self.assertEqual([x[1] for x in self.invoked], ['execute_query'])

    async def test_scope_and_single_dispatch_after_lost_reply(self):
        owner, other = self.connect(), self.connect()
        with self.assertRaisesRegex(ToolError, 'invalid debug command or arguments'):
            await owner.call('debug_continue', {'unexpected': True}, self.key)
        with self.assertRaisesRegex(ToolError, 'invalid measurement command or arguments'):
            await owner.call('debug_measure_list', {'unexpected': True}, self.key)
        with self.assertRaisesRegex(ToolError, 'invalid measurement command or arguments'):
            await owner.call('debug_measure_stop', {'measurement_id': ''}, self.key)
        result = await owner.call('list_channels', {}, self.key)
        self.assertEqual(result.structuredContent['result']['channel_count'], 1)
        for hidden in ('other', 'private', 'hidden', 'sensitive'):
            self.assertNotIn(hidden, result.model_dump_json())
        await other.call('debug_attach', {}, self.key)
        self.assertNotEqual(self.invoked[0][0], self.invoked[1][0])
        self.response_failure = True
        with self.assertRaisesRegex(ToolError, 'upstream_response_unknown'):
            await owner.call('debug_measure_stop', {}, self.key)
        with self.assertRaises(ToolError):
            await owner.call('debug_measure_stop', {}, self.key)
        self.assertEqual([x[1] for x in self.invoked], ['list_channels', 'debug_attach', 'debug_measure_stop'])
