"""Offline tests for TASK-093 and TASK-094. Snapshots are fixtures, the published table is real."""
from contextlib import redirect_stderr, redirect_stdout
from copy import deepcopy
from io import StringIO
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

import parity_matrix as matrix


class ParityMatrixTests(unittest.TestCase):
    def test_published_matrix_names_conditions_and_totals(self):
        markdown = (matrix.ROOT / 'docs/mcp-tool-matrix.md').read_text(encoding='utf-8-sig')
        header, _, totals, *rows = [
            [cell.strip().replace('¹', '').strip('*') for cell in line.strip('|').split('|')]
            for line in markdown.splitlines() if line.startswith('|')]
        labels = header[2:]
        # A question mark refers only to the 19 unverified extensions on X.
        profiles = {
            'Go HTTP': ('http', 'http-debug'), 'Go файл': ('file', 'file-debug'),
            'Go X': ('file', 'file'), 'Go DVC': ('dvc-controls', 'dvc-debug'),
            'Встроенный': ('embedded', 'embedded-debug'), 'Py HTTP': ('python', 'python'),
            'Py файл': ('python-file', 'python-file'), 'Py → Go HTTP': ('http', 'python-http-debug'),
            'Py → Go файл': ('file', 'python-file-debug'), 'Go Host': ('go-host', 'go-host'),
            'Py Host': ('python-host', 'python-host'), 'EPF COM': ('server-object', 'server-object'),
            '/debug/mcp': (None, None),
        }
        self.assertCountEqual(labels, profiles.keys())
        self.assertEqual(len(totals), len(header))
        names = [row[0].strip('`') for row in rows]
        self.assertCountEqual(names, matrix.expected('file-debug', matrix.PROTOCOLS[0], False))
        self.assertTrue(all(len(row) == len(header) and row[1] for row in rows))

        def commands(profile):
            if profile is None:
                return matrix.DEBUG - {'debug_status'}
            return matrix.expected(profile, matrix.PROTOCOLS[0], False)

        for i, label in enumerate(labels, start=2):
            base, full = map(commands, profiles[label])
            with self.subTest(column=label):
                counts = [len(base)] if base == full else [len(base), len(full)]
                self.assertEqual(totals[i], ' → '.join(map(str, counts)))
                for name, row in zip(names, rows):
                    if name in base:
                        mark = '✓'
                    elif name in full:
                        mark = 'З' if name in matrix.MEASURE else 'О'
                    elif label == 'Go X' and name in (matrix.DEBUG | matrix.MEASURE):
                        mark = '?'
                    else:
                        mark = '—'
                    self.assertEqual(row[i], mark, (label, name))

    def setUp(self):
        temp = TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.go = {r['name']: r['inputSchema'] for r in matrix.read_catalog(matrix.ROOT / 'go-proxy/catalog.json')}
        self.empty = {'type': 'object', 'properties': {}, 'additionalProperties': False}
        self.old = dict(self.go, get_channel_status=self.empty, list_channels=self.empty)
        self.query_key = self.go['execute_code_operation']['properties']['request_id']
        lookup = dict(self.empty, properties={'request_id': self.query_key}, required=['request_id'])
        self.http = dict(self.old, get_operation_by_request_id=lookup)
        self.debug = dict.fromkeys(matrix.DEBUG, self.empty)
        for name in ('debug_status', 'debug_attach'):
            self.debug[name] = dict(self.empty, properties={'target_type': {
                'type': 'string', 'enum': ['ServerEmulation']}})

    def save(self, name, stream, sse=None):
        folder = self.root / name
        folder.mkdir(exist_ok=True)
        for protocol, data in [('streamablehttp_client', stream), ('sse_client', stream if sse is None else sse)]:
            (folder / (protocol + '.json')).write_text(json.dumps(data), encoding='utf-8')
        return folder

    def test_http_file_and_python(self):
        python = matrix.read_catalog(matrix.ROOT / 'onec_mcp_toolkit_proxy/catalog.json')
        actual = {
            'http': self.save('http', self.http),
            'file': self.save('file', dict(self.http, request_clock_probe=self.empty)),
            'python': self.save('python', dict({r['name']: r['inputSchema'] for r in python},
                                               get_operation_by_request_id=self.http[matrix.LOOKUP],
                                               get_channel_status=self.empty, list_channels=self.empty)),
        }
        before = {'http': self.save('old', self.old)}
        report = matrix.compare(actual, before)
        self.assertEqual(report['errors'], [])
        self.assertEqual(report['profiles'], {'http': [18, 18], 'before/http': [17, 17],
                                              'file': [19, 19], 'python': [18, 18]})
        self.assertEqual(report['tools'][matrix.LOOKUP]['before/http'], [None, None])
        self.assertNotIn('dvc', report['profiles'])
        self.assertNotIn('dvc', '\n'.join(matrix.markdown(report)))

    def test_loss_replacement_and_false_publication(self):
        for lost, extra in ((True, False), (True, True), (False, True)):
            with self.subTest(lost=lost, extra=extra):
                snapshot = dict(self.http)
                if lost:
                    del snapshot['get_screenshot']
                if extra:
                    snapshot['catalog_probe'] = self.empty
                errors = matrix.compare({'http': self.save('bad', snapshot)}, {})['errors']
                self.assertEqual('get_screenshot' in str(errors), lost)
                self.assertEqual('catalog_probe' in str(errors), extra)

    def test_same_size_and_same_protocols_do_not_hide_changed_contract(self):
        mutated = deepcopy(self.http)
        mutated[matrix.LOOKUP]['properties']['request_id']['maxLength'] = 129
        report = matrix.compare({'http': self.save('http', mutated)}, {})
        self.assertIn('/properties/request_id/maxLength', str(report['errors']))
        self.assertEqual(report['profiles']['http'], [18, 18])

    def test_http_debug_requires_opt_in_and_matches_file(self):
        full = dict(self.http, **self.debug, **dict.fromkeys(matrix.MEASURE, self.empty))
        changed = deepcopy(full)
        changed['debug_attach']['additionalProperties'] = True
        actual = {'http-debug': self.save('new', full),
                  'file-debug': self.save('file', dict(full, request_clock_probe=self.empty))}
        report = matrix.compare(actual, {})
        self.assertEqual(report['errors'], [])
        self.assertEqual(report['profiles']['http-debug'], [37, 37])
        actual['http-debug'] = self.save('drift', changed)
        self.assertIn('debug_attach (/additionalProperties)', str(matrix.compare(actual, {})['errors']))
        self.assertIn('debug_attach', str(matrix.compare({'http': actual['http-debug']}, {})['errors']))

    def test_embedded_debug_upgrade_and_old_sse(self):
        plain = {name: value for name, value in self.go.items() if name not in ('get_operation', 'execute_code_operation')}
        plain['get_channel_status'] = self.empty
        debug = dict(plain, **self.debug)
        full = dict(debug, **dict.fromkeys(matrix.MEASURE, self.empty))
        old = self.save('old', full, plain)
        actual = {
            'embedded': self.save('plain', plain),
            'embedded-debug': self.save('new', full),
            'embedded-debug-legacy': self.save('mixed', debug, plain),
            'embedded-debug-legacy-sse': old,
        }
        report = matrix.compare(actual, {'embedded-debug': old})
        self.assertEqual(report['errors'], [])
        self.assertEqual(report['profiles']['embedded-debug'], [33, 33])
        self.assertEqual(report['profiles']['embedded-debug-legacy'], [23, 14])
        self.assertEqual(report['profiles']['before/embedded-debug'], [33, 14])
        missing = matrix.compare({'embedded-debug': old}, {})['errors']
        self.assertIn('sse_client', str(missing))
        self.assertIn('debug_measure_recover', str(missing))
        changed = deepcopy(full)
        changed['debug_status']['additionalProperties'] = True
        report = matrix.compare({'embedded-debug': self.save('new', changed)}, {'embedded-debug': old})
        self.assertIn('debug_status (/additionalProperties)', str(report['errors']))
        report = matrix.compare({'embedded-debug': self.save('new', full, changed)}, {})
        self.assertIn('Streamable HTTP ↔ SSE', str(report['errors']))

    def test_optional_dvc_requires_the_selected_profile(self):
        names = 'execute_query get_metadata get_operation execute_code_operation get_operation_by_request_id get_channel_status'
        legacy = {key: deepcopy(self.http[key]) for key in names.split()}
        for name in ('execute_query', 'get_metadata'):
            legacy[name]['properties']['request_id'] = self.query_key
        op = legacy['get_operation']
        op['additionalProperties'] = False
        op['properties']['operation_id'].update(format='uuid', description='Canonical nonzero operation UUID in lowercase')
        full = dict(legacy, list_channels=self.empty)
        for name in ('get_event_log', 'get_object_by_link', 'get_link_of_object', 'find_references_to_object',
                     'get_access_rights', 'get_bsl_syntax_help', 'get_screenshot'):
            full[name] = self.go[name]
        old = self.save('legacy', legacy)
        actual = {'dvc': self.save('dvc', dict(full, execute_code=self.go['execute_code'])),
                  'dvc-reads': self.save('reads-only', full),
                  'dvc-legacy': self.save('current-legacy', dict(legacy, list_channels=self.empty))}
        report = matrix.compare(actual, {'dvc': old})
        self.assertEqual(report['errors'], [])
        self.assertEqual(report['profiles']['dvc'], [15, 15])
        self.assertEqual(report['profiles']['dvc-reads'], [14, 14])
        self.assertIn('execute_code', str(matrix.compare({'dvc': actual['dvc-reads']}, {})['errors']))
        self.assertIn('execute_code', str(matrix.compare({'dvc-reads': actual['dvc']}, {})['errors']))
        self.assertIn('get_event_log', str(matrix.compare({'dvc': old}, {})['errors']))
        self.assertIn('get_event_log', str(matrix.compare({'dvc-legacy': actual['dvc']}, {})['errors']))

    def test_control_profile_rejects_replaced_name_and_changed_permission(self):
        controls = matrix.reference('dvc-controls')
        current = {name: controls[name] for name in matrix.expected('dvc-controls', matrix.PROTOCOLS[0], False)}
        self.assertEqual(len(current), 18)
        self.assertEqual(matrix.compare({'dvc-controls': self.save('ok', current)}, {})['errors'], [])
        current['other_session'] = current.pop('close_1c_session')
        current['set_approval_mode']['properties']['mode']['enum'].remove('session_allow')
        errors = str(matrix.compare({'dvc-controls': self.save('substitution', current)}, {})['errors'])
        for expected in ('close_1c_session', 'other_session', '/properties/mode/enum'):
            self.assertIn(expected, errors)

    def test_debug_routes_without_http_snapshot(self):
        controls = matrix.reference('dvc-controls')
        base = {name: controls[name] for name in matrix.expected('dvc-controls', matrix.PROTOCOLS[0], False)}
        debug = self.debug
        full = dict(debug, **dict.fromkeys(matrix.MEASURE, self.empty))
        dvc = dict(base, **full)
        py_http = dict(self.http, **full)
        py_file = dict(py_http, request_clock_probe=self.empty)
        actual = {
            'dvc-controls': self.save('controls', base),
            'dvc-debug': self.save('dvc', dvc),
            'dvc-debug-no-store': self.save('no-store', dict(base, **debug)),
            'python-http-debug': self.save('py-http', py_http),
            'python-file-debug': self.save('py-file', py_file),
        }
        report = matrix.compare(actual, {})
        self.assertEqual(report['errors'], [])
        self.assertEqual(report['profiles'], {
            'dvc-controls': [18, 18], 'dvc-debug': [37, 37], 'dvc-debug-no-store': [27, 27],
            'python-http-debug': [37, 37], 'python-file-debug': [38, 38],
        })
        changed = dict(dvc, debug_attach=dict(self.debug['debug_attach'], additionalProperties=True))
        changed['get_metadata'] = deepcopy(changed['get_metadata'])
        changed['get_metadata']['properties']['limit']['default'] = 99
        actual['dvc-debug'] = self.save('changed', changed)
        actual['dvc-debug-no-store'] = self.save('leak', dvc)
        actual['python-file-debug'] = self.save('missing', py_http)
        errors = str(matrix.compare(actual, {})['errors'])
        for expected in ('debug_attach (/additionalProperties)', '/properties/limit/default',
                         'debug_measure_recover', 'request_clock_probe'):
            self.assertIn(expected, errors)

    def test_server_target_depends_on_explicit_file_endpoint(self):
        http = dict(self.http, **self.debug, **dict.fromkeys(matrix.MEASURE, self.empty))
        file = dict(deepcopy(http), request_clock_probe=self.empty)
        for name in ('debug_status', 'debug_attach'):
            file[name]['properties']['target_type']['enum'].append('Server')
        actual = {'http-debug': self.save('http', http), 'python-file-debug': self.save('file', file)}
        self.assertIn('/properties/target_type/enum', str(matrix.compare(actual, {})['errors']))
        report = matrix.compare(actual, {}, ['python-file-debug'])
        self.assertEqual(report['errors'], [])
        self.assertIn('debug_file_endpoints', str(report['differences']))
        self.assertIn('/properties/target_type/enum', str(report['differences']))
        with self.assertRaises(ValueError):
            matrix.compare(actual, {}, ['http-debug'])
        # A configured endpoint is not a wildcard for arbitrary target types.
        file['debug_status']['properties']['target_type']['enum'].append('Unknown')
        self.save('file', file)
        self.assertIn('debug_status', str(matrix.compare(actual, {}, ['python-file-debug'])['errors']))

    def test_server_has_no_client_context_or_client_commands(self):
        common = matrix.READS - {'get_screenshot'} | {'execute_code', 'execute_query', 'get_metadata'}
        host = {name: deepcopy(self.go[name]) for name in common}
        host['execute_code']['properties']['execution_context']['enum'] = ['server']
        direct = {k: v for k, v in host.items() if k != 'get_bsl_syntax_help'}
        path = self.root / 'server-object.json'
        path.write_text(json.dumps(direct), encoding='utf-8')
        actual = {'go-host': self.save('go', host), 'server-object': self.root}
        report = matrix.compare(actual, {})
        self.assertEqual(report['errors'], [])
        self.assertEqual(report['profiles'], {'go-host': [9, 9], 'server-object': [8]})
        direct['execute_code'] = self.go['execute_code']
        direct['get_screenshot'] = self.go['get_screenshot']
        path.write_text(json.dumps(direct), encoding='utf-8')
        errors = str(matrix.compare(actual, {})['errors'])
        self.assertIn('execute_code', errors)
        self.assertIn('get_screenshot', errors)

    def test_strict_json_and_exit_status(self):
        folder = self.save('bad', self.old)
        with redirect_stdout(StringIO()) as output:
            self.assertEqual(matrix.main(['--actual', f'http={folder}', '--json']), 1)
            self.assertIn(matrix.LOOKUP, str(json.loads(output.getvalue())['errors']))
        path = folder / 'sse_client.json'
        path.write_text('{"duplicate": {}, "duplicate": {}}', encoding='utf-8')
        with self.assertRaisesRegex(ValueError, 'Duplicate'):
            matrix.load_snapshot(path)
        path.unlink()
        with redirect_stderr(StringIO()), self.assertRaises(SystemExit) as error:
            matrix.main(['--actual', f'http={folder}'])
        self.assertEqual(error.exception.code, 2)


if __name__ == '__main__':
    unittest.main()
