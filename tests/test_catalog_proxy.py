"""MCP contract checks using an isolated consumer and the SDK memory transport."""
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import AsyncMock, patch

from jsonschema import Draft202012Validator
from mcp.shared.memory import create_connected_server_and_client_session

from onec_mcp_toolkit_proxy import mcp_handler, tools
from onec_mcp_toolkit_proxy.catalog import read_catalog
from onec_mcp_toolkit_proxy.consumer_registry import HOST_TOOLS, consumer_registry
from onec_mcp_toolkit_proxy.response_formatter import format_tool_result


class CatalogTests(unittest.TestCase):
    def test_read_rejects_duplicate_fields_and_names(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'catalog.json'
            for contents in ('[{"name":"a","name":"b"}]', '[{"name":"a"},{"name":"a"}]'):
                path.write_text(contents, encoding='utf-8')
                with self.assertRaisesRegex(ValueError, 'Duplicate'):
                    read_catalog(path)

    def test_legacy_exports(self):
        names = (
            'set_approval_mode', 'execute_query', 'execute_code', 'get_metadata',
            'get_event_log', 'get_object_by_link', 'get_link_of_object',
            'find_references_to_object', 'get_access_rights', 'get_bsl_syntax_help',
            'get_screenshot', 'restart_1c_session', 'close_1c_session',
        )
        self.assertEqual(tuple(schema['name'] for schema in tools.ALL_TOOL_SCHEMAS), names)
        for name, schema in zip(names, tools.ALL_TOOL_SCHEMAS):
            self.assertIs(schema, getattr(tools, name.upper() + '_SCHEMA'))
            self.assertEqual(set(schema), {'name', 'inputSchema', 'description'})


class CatalogProtocolTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.mcp = mcp_handler.mcp
        owners = patch.object(consumer_registry, 'consumers', {})
        owners.start()
        self.addCleanup(owners.stop)
        self.execute = AsyncMock(return_value={'success': True, 'data': []})
        dispatch = patch.object(mcp_handler, '_execute_bound_1c_command', self.execute)
        dispatch.start()
        self.addCleanup(dispatch.stop)

    async def test_diagnostic_requires_a_fresh_capability_even_for_direct_calls(self):
        consumer_registry.bind('default', 'legacy')
        owner = consumer_registry.consumers['default']
        entries = {r['name']: r for r in read_catalog() if r['scope'] == 'diagnostic'}
        current = {'version': 1, 'capabilities': ['diag_' + name for name in entries]}
        async with create_connected_server_and_client_session(self.mcp) as client:
            for reports, ttl in [([current, {}], 30), ([current], 0), ([dict(current, version=True)], 30)]:
                owner.observe_diagnostics(reports, ttl)
                self.assertFalse(entries.keys() & {t.name for t in (await client.list_tools()).tools})
                reply = await client.call_tool('analyze_query', {'query': 'SELECT 1'})
                self.assertIn('tool_unavailable', reply.content[0].text)
            self.execute.assert_not_awaited()
            owner.observe_diagnostics([current], 30)
            visible = {t.name: t for t in (await client.list_tools()).tools}
            for name, entry in entries.items():
                self.assertEqual(visible[name].inputSchema, entry['inputSchema'])
                Draft202012Validator.check_schema(visible[name].inputSchema)
            bad = await client.call_tool('inspect_document', {'link': 'x', 'registers': [{'resources': []}]})
            self.assertTrue(bad.isError)
            self.execute.assert_not_awaited()
            self.execute.return_value = {'success': False, 'error': 'delivery_unknown'}
            reply = await client.call_tool('analyze_query', {'query': 'SELECT 1'})
            self.assertIn('delivery_unknown', reply.content[0].text)
            self.execute.assert_awaited_once()

    async def test_public_schemas_and_handlers(self):
        entries = {row['name']: row for row in read_catalog()}
        consumer_registry.bind('default', 'legacy')
        async with create_connected_server_and_client_session(self.mcp) as client:
            published = (await client.list_tools()).tools
            local = {'get_operation_by_request_id', 'get_channel_status', 'list_channels'}
            legacy = {name for name, row in entries.items() if row['scope'] != 'diagnostic'}
            self.assertCountEqual([t.name for t in published], legacy | local)
            for t in published:
                if t.name not in local:
                    entry = entries[t.name]
                    self.assertEqual(t.description, entry['description'])
                    self.assertEqual(t.inputSchema, entry['inputSchema'])
                    self.assertEqual(t.outputSchema, entry['outputSchema'])
                self.assertNotIn('handler', t.model_dump())
                self.assertNotIn('scope', t.model_dump())
                Draft202012Validator.check_schema(t.inputSchema)
                Draft202012Validator.check_schema(t.outputSchema)
            for impl in self.mcp._tool_manager.list_tools():
                schema = entries[impl.name]['inputSchema']
                self.assertEqual(set(impl.parameters['properties']), set(schema['properties']), impl.name)
                self.assertCountEqual(impl.parameters.get('required', []), schema.get('required', []))
            for mode in ('deny', 'ask', 'session_allow'):
                self.execute.return_value = {'success': True, 'data': {'mode': mode}}
                result = await client.call_tool('set_approval_mode', {'mode': mode})
                self.assertFalse(result.isError, result.content)
                self.assertEqual(self.execute.await_args.args[:3],
                                 ('set_approval_mode', {'mode': mode}, 'default'))
            rejected = await client.call_tool('set_approval_mode', {'mode': 'ask', 'persist': True})
            self.assertTrue(rejected.isError)
            self.assertEqual(self.execute.await_count, 3)

    async def test_json_and_toon_results(self):
        consumer_registry.bind('default', 'legacy')
        ref = {'_objectRef': True, 'УникальныйИдентификатор': 'b606add3-6ded-4a0a-a452-0390001d3648',
               'ТипОбъекта': 'СправочникСсылка.Контрагенты'}
        cases = (
            ('execute_query', {'query': 'ВЫБРАТЬ 1 КАК Ответ'}, [{'Ответ': 1}]),
            ('find_references_to_object', {'target_object_description': ref,
                                           'search_scope': ['documents']}, {'count': 0}),
            ('set_approval_mode', {'mode': 'ask'}, {'mode': 'ask', 'previous_mode': 'deny'}),
        )
        async with create_connected_server_and_client_session(self.mcp) as client:
            await client.list_tools()
            for name, args, data in cases:
                for fmt in ('json', 'toon'):
                    row = format_tool_result({'success': True, 'data': data}, fmt)
                    self.execute.return_value = row
                    reply = await client.call_tool(name, args)
                    self.assertFalse(reply.isError, reply.content)
                    self.assertEqual(reply.structuredContent['result'], row)

    async def test_native_calls_preserve_a_1c_refusal(self):
        consumer_registry.bind('default', 'legacy')
        ref = {'_objectRef': True, 'УникальныйИдентификатор': 'b606add3-6ded-4a0a-a452-0390001d3648',
               'ТипОбъекта': 'СправочникСсылка.Контрагенты'}
        examples = {
            'set_approval_mode': {'mode': 'ask'},
            'execute_query': {'query': 'ВЫБРАТЬ 1 КАК Ответ'},
            'execute_code': {'code': 'Результат = 1;'},
            'get_metadata': {'meta_type': 'Справочники'},
            'get_event_log': {},
            'get_object_by_link': {'link': 'e1cib/data/Справочник.Контрагенты?ref=' + '1' * 32},
            'get_link_of_object': {'object_description': ref},
            'find_references_to_object': {'target_object_description': ref, 'search_scope': ['documents']},
            'get_access_rights': {'metadata_object': 'Справочник.Контрагенты'},
            'get_bsl_syntax_help': {'keywords': ['Строка']},
            'get_screenshot': {}, 'restart_1c_session': {}, 'close_1c_session': {},
        }
        self.execute.return_value = {'success': False, 'error': 'declined', 'data': None}
        async with create_connected_server_and_client_session(self.mcp) as client:
            await client.list_tools()
            for name, args in examples.items():
                with self.subTest(name=name):
                    reply = await client.call_tool(name, args)
                    self.assertFalse(reply.isError, reply.content)
                    self.assertEqual(reply.structuredContent['result'], self.execute.return_value)
                    self.assertEqual(self.execute.await_args.args[0], name)
            self.assertEqual(self.execute.await_count, len(examples))

    async def test_operation_bounds_and_independent_status(self):
        snapshot = {'success': True, 'status': 'failed', 'execution_outcome': 'failed',
                    'delivery_status': 'summary_only', 'result_available': False, 'result': None}
        with patch('onec_mcp_toolkit_proxy.operation_api.execute_operation', return_value=snapshot) as submit, \
             patch('onec_mcp_toolkit_proxy.operation_api.operation_status', return_value=snapshot):
            async with create_connected_server_and_client_session(self.mcp) as client:
                await client.list_tools()
                for key, wait in (('x', 0), ('я' * 128, 30000), ('', 1), ('y' * 129, 1),
                                  ('x', -1), ('x', 30001), ('x', True)):
                    reply = await client.call_tool('execute_code_operation', {
                        'code': 'Результат = 1;', 'request_id': key, 'wait_timeout_ms': wait,
                    })
                    self.assertEqual(reply.isError, not (key and len(key) <= 128 and
                                                        type(wait) is int and 0 <= wait <= 30000))
                self.assertEqual(submit.await_count, 2)
                reply = await client.call_tool('get_operation', {'operation_id': 'test'})
                self.assertEqual(reply.structuredContent['result'], snapshot)

    async def test_server_owner_filter_is_scoped_to_current_channel(self):
        owner = consumer_registry.bind('default', 'server_host', tools={'execute_code', 'execute_query'})
        code = next(row for row in read_catalog() if row['name'] == 'execute_code')
        async with create_connected_server_and_client_session(self.mcp) as client:
            filtered = {t.name: t for t in (await client.list_tools()).tools}
            self.assertEqual(set(filtered), owner.tools)
            self.assertEqual(filtered['execute_code'].description, code['serverDescription'])
            self.assertEqual(filtered['execute_code'].inputSchema['properties']['execution_context']['enum'],
                             ['server'])
            reply = await client.call_tool('execute_code', {'code': 'Результат = 1;', 'execution_context': 'client'})
            self.assertFalse(reply.structuredContent['result']['success'])
            self.execute.assert_not_awaited()
            reply = await client.call_tool('execute_query', {'query': 'ВЫБРАТЬ 1 КАК Ответ'})
            self.assertTrue(reply.structuredContent['result']['success'])
            self.execute.assert_awaited_once()
            consumer_registry.retire(owner)
            self.assertEqual((await client.list_tools()).tools, [])
            consumer_registry.bind('default', 'legacy')
            full = {t.name: t for t in (await client.list_tools()).tools}
            self.assertEqual(full['execute_code'].description, code['description'])
            self.assertEqual(full['execute_code'].inputSchema['properties']['execution_context']['enum'],
                             ['server', 'client'])

    async def test_direct_operations_cannot_bypass_host_catalog(self):
        owner = consumer_registry.bind('default', 'server_host')
        with patch('onec_mcp_toolkit_proxy.operation_api.execute_operation') as submit, \
             patch('onec_mcp_toolkit_proxy.operation_api.operation_status') as status:
            async with create_connected_server_and_client_session(self.mcp) as client:
                for expected in ('tool_unavailable', 'consumer_changed'):
                    for name, args in (
                        ('get_operation', {'operation_id': 'previous'}),
                        ('get_operation_by_request_id', {'request_id': 'previous'}),
                        ('get_channel_status', {}),
                        ('list_channels', {}),
                        ('execute_code_operation', {'request_id': 'key', 'code': 'Результат = 1;'}),
                    ):
                        reply = await client.call_tool(name, args)
                        self.assertEqual(reply.structuredContent['result'], {'success': False, 'error': expected})
                    consumer_registry.retire(owner)
            submit.assert_not_awaited()
            status.assert_not_awaited()
            self.execute.assert_not_awaited()

    async def test_form_extension(self):
        # AC-07 sets this variable in a separate checkout containing the real
        # generated catalog. The ordinary suite uses an in-memory fixture only.
        name = os.environ.get('TOOLKIT_TEST_CATALOG_EXTENSION')
        if not name:
            name = 'catalog_probe'
            for field in ('_catalog', '_extensions', '_validators', '_server_descriptions'):
                keep = patch.object(self.mcp, field, getattr(self.mcp, field))
                keep.start()
                self.addCleanup(keep.stop)
            self.mcp.load_catalog(read_catalog() + [{
                'name': name, 'description': 'Read a test value', 'scope': 'form_read',
                'handler': 'ПроверитьКаталогMCP',
                'inputSchema': {'type': 'object', 'properties': {'value': {'type': 'string'}},
                                'required': ['value'], 'additionalProperties': False},
                'outputSchema': {'type': 'object', 'properties': {'result': {'type': 'object'}},
                                 'required': ['result']},
            }])
        self.assertIn(name, self.mcp._extensions)
        channel = 'isolated-form'
        owner = consumer_registry.bind(channel, 'file')
        with patch.object(mcp_handler, '_get_channel_from_context', return_value=channel):
            async with create_connected_server_and_client_session(self.mcp) as client:
                tools = (await client.list_tools()).tools
                self.assertEqual([t.name for t in tools].count(name), 1)
                self.execute.return_value = {'success': True, 'data': 'probe'}
                reply = await client.call_tool(name, {'value': 'probe'})
                self.assertFalse(reply.isError, reply.content)
                self.assertEqual(reply.structuredContent, {'result': self.execute.return_value})
                self.assertEqual(json.loads(reply.content[0].text), self.execute.return_value)
                self.assertEqual(self.execute.await_args.args[:3], (name, {'value': 'probe'}, channel))
                for invalid in ({}, {'value': 1}, {'value': 'probe', 'extra': True}):
                    self.assertTrue((await client.call_tool(name, invalid)).isError)
                consumer_registry.retire(owner)
                consumer_registry.bind(channel, 'server_host')
                self.assertEqual({t.name for t in (await client.list_tools()).tools}, HOST_TOOLS)
                denied = await client.call_tool(name, {'value': 'probe'})
                self.assertEqual(denied.structuredContent['result'], {'success': False, 'error': 'tool_unavailable'})
                self.execute.assert_awaited_once()
