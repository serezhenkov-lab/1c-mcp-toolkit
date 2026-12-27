"""Compare saved MCP input schemas without starting a proxy or 1C.

python -B go-proxy/parity_matrix.py --actual http=PATH --actual file=PATH \
    --before http=OLD_PATH --before file=OLD_PATH

Each PATH is one catalog_stand run, never a directory of mixed runs.
For a direct EPF server object, supply the directory containing
server-object.json from catalog_object.ps1 -Reads. The checker reads
only the named snapshots. It does not infer dispatch,
authorization, output schemas or the availability of any omitted route.
Use --before to check the entire previous schema, including native EPF and
debugger-specific constraints that have no equivalent in the proxy catalog.
Use --debug-file-endpoint ROUTE for each file profile whose channel has
debug_file_endpoints configured. Do not infer this option from its snapshot.
"""
import argparse
from copy import deepcopy
import json
from pathlib import Path
import re
import sys

ROOT = Path(__file__).resolve().parents[1]
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))
from onec_mcp_toolkit_proxy.catalog import _unique_fields, read_catalog


# Independent expectations for a form with all application functions enabled.
# Do not derive these sets from the lists or registrations under test.
READS = set('''get_event_log get_object_by_link get_link_of_object find_references_to_object
               get_access_rights get_bsl_syntax_help get_screenshot'''.split())
FORM = READS | set('''execute_query get_metadata execute_code restart_1c_session
                      close_1c_session set_approval_mode'''.split())
DEBUG = set('''debug_status debug_attach debug_set_breakpoint debug_wait_for_stop
               debug_get_call_stack debug_get_variables debug_continue
               debug_clear_breakpoint debug_detach'''.split())
MEASURE = {'debug_measure_' + op for op in 'start stop results clear list pin delete extend recover compare'.split()}
OPERATIONS = {'execute_code_operation', 'get_operation'}
LOOKUP = 'get_operation_by_request_id'
STATUS = 'get_channel_status'
ROUTES = ('http', 'http-debug', 'file', 'file-debug', 'file-debug-dynamic', 'python', 'embedded', 'embedded-debug',
          'embedded-debug-legacy', 'embedded-debug-legacy-sse', 'dvc-controls', 'dvc-debug', 'dvc-debug-no-store',
          'dvc', 'dvc-reads', 'dvc-legacy', 'python-http-debug', 'python-file-debug',
          'go-host', 'python-host', 'server-object', 'python-file')
PROTOCOLS = ('streamablehttp_client', 'sse_client')
FILE_DEBUG = ('file-debug', 'file-debug-dynamic', 'python-file-debug')
EMPTY = {'type': 'object', 'properties': {}, 'additionalProperties': False}


def expected(route, protocol, before):
    if route in ('python-http-debug', 'python-file-debug'):
        # A dedicated Python endpoint forwards this channel to Go. The
        # legacy Python handler has a different authorization contract.
        return expected(route.removeprefix('python-'), protocol, before)
    if route in ('go-host', 'python-host', 'server-object'):
        server = READS - {'get_screenshot'} | {'execute_code', 'execute_query', 'get_metadata'}
        return server - {'get_bsl_syntax_help'} if route == 'server-object' else server
    if route.startswith('dvc'):
        base = OPERATIONS | {'execute_query', 'get_metadata', LOOKUP, STATUS}
        if before:
            return base
        base.add('list_channels')
        if route == 'dvc-legacy':
            return base
        if route == 'dvc-controls':
            return base | FORM
        if route in ('dvc-debug', 'dvc-debug-no-store'):
            return base | FORM | DEBUG | (MEASURE if route == 'dvc-debug' else set())
        return base | READS if route == 'dvc-reads' else base | READS | {'execute_code'}
    if route.startswith('embedded'):
        base = FORM | {STATUS}
        # The old native SSE adapter had no debugger binding. An old
        # component/proxy pair also lacked negotiated measurement profiles.
        legacy = route == 'embedded-debug-legacy'
        old_sse = before or legacy or route == 'embedded-debug-legacy-sse'
        if route == 'embedded' or old_sse and protocol == 'sse_client':
            return base
        return base | DEBUG if legacy else base | DEBUG | MEASURE
    base = FORM | OPERATIONS
    if route in ('python', 'python-file') and before:
        return base
    base |= {STATUS, 'list_channels'}
    if not before:
        base.add(LOOKUP)
    if route.startswith('file'):
        base.add('request_clock_probe')
    return base | DEBUG | MEASURE if route.startswith('file-debug') or route == 'http-debug' else base


def reference(route):
    # Reuse the published contracts for the current release only. Old
    # captures serve as independent evidence, not a generated baseline.
    if route in ('python-http-debug', 'python-file-debug'):
        return reference(route.removeprefix('python-'))
    folder = 'onec_mcp_toolkit_proxy' if route.startswith('python') else 'go-proxy'
    schemas = {row['name']: row['inputSchema'] for row in read_catalog(ROOT / folder / 'catalog.json')}
    if route in ('go-host', 'python-host', 'server-object'):
        schemas['execute_code']['properties']['execution_context']['enum'] = ['server']
    key = schemas['execute_code_operation']['properties']['request_id']
    schemas[LOOKUP] = dict(EMPTY, properties={'request_id': key}, required=['request_id'])
    for name in (STATUS, 'list_channels', 'request_clock_probe'):
        schemas[name] = EMPTY
    if route.startswith('dvc'):
        for name in ('execute_query', 'get_metadata'):
            schemas[name]['properties']['request_id'] = key
        op = schemas['get_operation']
        op['additionalProperties'] = False
        op['properties']['operation_id'].update(format='uuid', description='Canonical nonzero operation UUID in lowercase')
        if route in ('dvc-controls', 'dvc-debug', 'dvc-debug-no-store'):
            schemas['set_approval_mode']['properties']['mode']['enum'] = ['deny', 'ask', 'session_allow']
            for name in ('restart_1c_session', 'close_1c_session'):
                schemas[name]['additionalProperties'] = False
    return schemas


def load_snapshot(path):
    data = json.loads(path.read_text(encoding='utf-8-sig'), object_pairs_hook=_unique_fields)
    if not isinstance(data, dict):
        raise ValueError(f'{path.name} — ожидался объект с именами и входными схемами')
    for name, schema in data.items():
        if (not re.fullmatch(r'[a-zA-Z0-9_.-]+', name) or not isinstance(schema, dict)
                or schema.get('type') != 'object' or not isinstance(schema.get('properties', {}), dict)
                or not isinstance(schema.get('required', []), list)
                or not all(isinstance(item, str) for item in schema.get('required', []))):
            raise ValueError(f'{path.name} — неверное имя или входная схема {name!r}')
    return data


def canonical(schema):
    # Key order is immaterial. Preserve nulls, defaults, bounds, false vs 0,
    # descriptions and array order so a published schema edit is visible.
    return json.dumps(schema, sort_keys=True, ensure_ascii=False, allow_nan=False)


def changed_paths(left, right, path=''):
    if isinstance(left, dict) and isinstance(right, dict):
        for key in sorted(left.keys() | right.keys()):
            child = path + '/' + key.replace('~', '~0').replace('/', '~1')
            if key not in left or key not in right:
                yield child
            else:
                yield from changed_paths(left[key], right[key], child)
    elif canonical(left) != canonical(right):
        yield path or '/'


def compare(actual, before, file_endpoints=()):
    errors, observations, profiles = [], [], {}
    if set(file_endpoints) - (set(FILE_DEBUG) & actual.keys()):
        raise ValueError('Для debug_file_endpoints нужен фактический снимок файловой отладки')

    def fields(schema):
        return {key: sorted(schema.get(key, [])) for key in ('properties', 'required')}

    def check(label, left, right, fields_only=False):
        for name in sorted(left.keys() & right.keys()):
            a, b = left[name], right[name]
            if fields_only and name in FORM:
                # EPF has its own descriptions, null handling and constraints.
                # The generator also checks field names and required arguments.
                a, b = fields(a), fields(b)
            paths = list(changed_paths(a, b))
            if paths:
                errors.append(f'{label} — изменена схема {name} ({", ".join(paths)})')

    for previous, sources in ((False, actual), (True, before)):
        for route, folder in sorted(sources.items()):
            label = ('before/' if previous else '') + route
            pair = {}
            protocols = ('server-object',) if route == 'server-object' else PROTOCOLS
            for protocol in protocols:
                snapshot = load_snapshot(folder / (protocol + '.json'))
                pair[protocol] = snapshot
                want = expected(route, protocol, previous)
                key = f'{label}/{protocol}'
                for reason, names in (('пропали', want - snapshot.keys()), ('лишние', snapshot.keys() - want)):
                    if names:
                        errors.append(f'{key} — {reason} {", ".join(sorted(names))}')
            profiles[label] = pair
            stream = pair[protocols[0]]
            if route == 'server-object':
                context = stream.get('execute_code', {}).get('properties', {}).get('execution_context')
                if not isinstance(context, dict) or context.get('enum') != ['server']:
                    errors.append(f'{label} — неверный контекст execute_code')
            else:
                check(label + ' Streamable HTTP ↔ SSE', stream, pair[protocols[1]])
            if route.startswith('embedded-debug') and (previous or 'legacy' in route):
                observations.append(f'{label} — прежний SSE без привязки отладчика')
            if previous:
                for protocol in protocols:
                    check(f'{route}/{protocol} до и после', pair[protocol], profiles[route][protocol])
                    added = profiles[route][protocol].keys() - pair[protocol].keys()
                    if added:
                        observations.append(f'{route}/{protocol} — добавлены {", ".join(sorted(added))}')
            else:
                check(label + ' и каталог', reference(route), stream, fields_only=route.startswith('embedded') or route == 'server-object')
                if route.startswith('embedded') and route not in before:
                    observations.append(f'{label} — в EPF с каталогом сверены имена и обязательность полей. '
                                        'Для полной проверки изменений схемы нужен прежний снимок.')
                if route == 'dvc-reads':
                    observations.append('dvc-reads — форма с form_reads_v1 без direct_code_v1 публикует код только через операцию')
                if route == 'dvc-legacy':
                    observations.append('dvc-legacy — без form_reads_v1 доступны прежние шесть имён и локальный list_channels')
    if 'python' in actual and 'python-file' in actual:
        check('python ↔ python-file', profiles['python'][PROTOCOLS[0]], profiles['python-file'][PROTOCOLS[0]])
    # Check each debug schema against the first peer offering the tool.
    # A missing HTTP snapshot must not suppress a file ↔ DVC comparison.
    debug_baselines = {}
    for route in sorted(actual):
        if '-debug' not in route:
            continue
        stream = profiles[route][PROTOCOLS[0]]
        if route in file_endpoints:
            observations.append(f'{route} — debug_file_endpoints задан, debug_status и debug_attach '
                                'допускают также Server. Разрешение цели проверяется при вызове.')
        for name in sorted((DEBUG | MEASURE) & stream.keys()):
            current = stream[name]
            if name in ('debug_status', 'debug_attach'):
                allowed = ['ServerEmulation'] + (['Server'] if route in file_endpoints else [])
                target = current['properties'].get('target_type') if 'properties' in current else None
                if not isinstance(target, dict) or target.get('enum') != allowed:
                    errors.append(f'{route} — изменена схема {name} (/properties/target_type/enum), ожидалось {allowed}')
                elif route in file_endpoints:
                    # Preserve the raw difference in the matrix. Exclude only
                    # this explicitly authorized value from the peer check.
                    current = deepcopy(current)
                    current['properties']['target_type']['enum'] = ['ServerEmulation']
            peer, schema = debug_baselines.setdefault(name, (route, current))
            if route != peer:
                check(peer + ' ↔ ' + route, {name: schema}, {name: current})
    for peer, route in [('http-debug', 'http'), ('http-debug', 'file-debug'),
                        ('http-debug', 'file-debug-dynamic'), ('http-debug', 'python-http-debug'),
                        ('file-debug', 'file-debug-dynamic'), ('file-debug', 'python-file-debug'),
                        ('dvc-controls', 'dvc-debug'),
                        ('dvc-controls', 'dvc-debug-no-store')]:
        if peer in actual and route in actual:
            left = {k: v for k, v in profiles[peer][PROTOCOLS[0]].items() if k not in DEBUG | MEASURE}
            check(peer + ' ↔ ' + route, left, profiles[route][PROTOCOLS[0]])
    if 'embedded' in actual and 'embedded-debug' in actual:
        check('embedded ↔ embedded-debug', profiles['embedded'][PROTOCOLS[0]], profiles['embedded-debug'][PROTOCOLS[0]])

    # A group number refers to one exact input schema within a single row.
    # Cross-adapter variations are shown even when allowed by both contracts.
    matrix = {}
    names = sorted({name for pair in profiles.values() for data in pair.values() for name in data})
    for name in names:
        groups, row = {}, {}
        for label, pair in profiles.items():
            cells = []
            for data in pair.values():
                if name not in data:
                    cells.append(None)
                    continue
                key = canonical(data[name])
                cells.append(groups.setdefault(key, len(groups) + 1))
            row[label] = cells
        matrix[name] = row
        if len(groups) > 1:
            first, *others = map(json.loads, groups)
            for number, schema in enumerate(others, 2):
                paths = list(changed_paths(first, schema))
                observations.append(f'{name} — схемы 1 и {number} ({", ".join(paths)})')
    return {
        'profiles': {label: [len(data) for data in pair.values()] for label, pair in profiles.items()},
        'tools': matrix, 'differences': observations, 'errors': errors,
    }


def markdown(report):
    def row(title, values):
        cells = [' / '.join('—' if n is None else str(n) for n in pair) for pair in values]
        return '| ' + ' | '.join([title, *cells]) + ' |'

    profiles = report['profiles']
    yield '# Сравнение имён и схем входов Toolkit'
    yield ''
    yield 'Для сетевых подключений в ячейке указаны Streamable HTTP и SSE. В строке одного имени одинаковые номера означают одну входную схему во всех таблицах. Прочерк означает отсутствие имени. В разделе показаны только имена, встречающиеся хотя бы в одном из его столбцов.'
    if 'server-object' in profiles:
        yield 'Для server-object одна ячейка соответствует прямой проверке объекта EPF через COM без сети и формы.'
    yield f'Ошибок сверки имён и входных схем — {len(report["errors"])}. Результаты исполнения в эти снимки не входят.'
    yield ''
    def section(title, columns):
        selected = [name for name in columns if name in profiles]
        if not selected:
            return
        yield '## ' + title
        yield ''
        yield '| Имя | ' + ' | '.join(selected) + ' |'
        yield '|' + '---|' * (len(selected) + 1)
        yield row('Всего', [profiles[key] for key in selected])
        for name, entries in report['tools'].items():
            values = [entries[key] for key in selected]
            if any(any(pair) for pair in values):
                yield row(name, values)
        yield ''

    yield from section('Форма', ('http', 'file', 'dvc-controls', 'dvc', 'embedded', 'python', 'python-file'))
    yield from section('Отладка и замеры', ('http-debug', 'file-debug', 'file-debug-dynamic', 'embedded-debug',
                                             'dvc-debug', 'dvc-debug-no-store', 'python-http-debug', 'python-file-debug'))
    yield from section('Серверный исполнитель', ('go-host', 'python-host', 'server-object'))
    yield from section('Смешанные версии', ('dvc-legacy', 'dvc-reads', 'embedded-debug-legacy-sse', 'embedded-debug-legacy'))
    yield from section('Исходные снимки', (key for key in profiles if key.startswith('before/')))
    for key, title in (('differences', 'Различия схем и условий'), ('errors', 'Ошибки проверки')):
        if report[key]:
            yield '## ' + title + '\n'
            for note in report[key]:
                if key == 'differences' and len(note) > 360:
                    note = note[:320].rsplit(', ', 1)[0] + '… (полный перечень в --json)'
                yield '- ' + note


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    for option in ('--actual', '--before'):
        parser.add_argument(option, action='append', metavar='ROUTE=DIR', default=[],
                            required=option == '--actual', help=', '.join(ROUTES))
    parser.add_argument('--json', action='store_true')
    parser.add_argument('--debug-file-endpoint', action='append', choices=FILE_DEBUG, default=[],
                        help='Профиль с явно заданным debug_file_endpoints')
    args = parser.parse_args(argv)

    def paths(entries):
        result = {}
        for item in entries:
            route, sep, folder = item.partition('=')
            if not sep or not folder or route not in ROUTES or route in result:
                parser.error(f'Неверный или повторный профиль {item}')
            result[route] = Path(folder)
        return result

    actual, before = paths(args.actual), paths(args.before)
    if before.keys() - actual.keys():
        parser.error('Для каждого прежнего снимка нужен новый снимок того же профиля')
    try:
        report = compare(actual, before, args.debug_file_endpoint)
    except (OSError, ValueError) as error:
        parser.error(str(error))
    print(json.dumps(report, ensure_ascii=False, indent=2) if args.json else '\n'.join(markdown(report)))
    return int(bool(report['errors']))


if __name__ == '__main__':
    sys.exit(main())
