"""Exercise the diagnostic reads on a local disposable stand from prepare.ps1."""
import argparse
import asyncio
import ctypes
from ctypes import wintypes
import json
from pathlib import Path
import sqlite3
import sys
from types import SimpleNamespace
from urllib.parse import urlparse

import win32gui
import win32process

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / 'go-proxy'))
from catalog_stand import run, streamablehttp_client, ClientSession


def rows(count):
    # Five fixture documents yield 625 combinations before applying the limit.
    sources = ', '.join(f'Документ.ПриходнаяНакладная КАК Д{n}' for n in range(4))
    return f'ВЫБРАТЬ ПЕРВЫЕ {count} Д0.Номер КАК Н ПОМЕСТИТЬ ВТ{count} ИЗ {sources}'


def size(data):
    return len(json.dumps(data, ensure_ascii=False, separators=(',', ':')).encode())


class ThreadInfo(ctypes.Structure):
    _fields_ = [('size', wintypes.DWORD), ('flags', wintypes.DWORD),
                ('active', wintypes.HWND), ('focus', wintypes.HWND),
                ('other', wintypes.HWND * 4), ('caret', wintypes.RECT)]


def client_focus(pid):
    threads = set()
    def collect(hwnd, unused):
        thread, owner = win32process.GetWindowThreadProcessId(hwnd)
        if owner == pid and win32gui.GetClassName(hwnd).startswith('V8TopLevelFrame'):
            threads.add(thread)
    win32gui.EnumWindows(collect, None)
    assert threads, '1C window not found'
    state = {}
    for thread in threads:
        info = ThreadInfo()
        info.size = ctypes.sizeof(info)
        if not ctypes.windll.user32.GetGUIThreadInfo(thread, ctypes.byref(info)):
            raise ctypes.WinError()
        state[thread] = (info.active, info.focus)
    return state


async def window_focus(pid):
    # A hidden 1C frame can briefly lose its focus handle even while idle.
    # Retry only a missing handle, never a change to a different window.
    foreground = win32gui.GetForegroundWindow()
    state = client_focus(pid)
    active = {thread: pair[0] for thread, pair in state.items()}
    for attempt in range(11):
        if all(not hwnd or focused for hwnd, focused in state.values()):
            return state, foreground
        if attempt == 10:
            raise AssertionError('1C focus handle unavailable after 0.5 s')
        await asyncio.sleep(.05)
        assert foreground == win32gui.GetForegroundWindow(), 'Windows foreground window changed'
        state = client_focus(pid)
        assert active == {thread: pair[0] for thread, pair in state.items()}, '1C active window changed'


async def check_report(read, instance, before, focus=None):
    def validate(data, enabled):
        projection = data['composition']
        assert projection['source'] == 'composer_copy' and projection['status'] == 'ok', projection
        assert data['scope']['variant_modified'] is enabled
        assert isinstance(data['scope']['user_settings_modified'], bool)
        assert isinstance(data['scope']['variant_key_present'], bool)
        assert '2025-01' not in str(data) and '31.01.2025' not in str(data)
        for items in (data['sections'][0]['items'], projection['items']):
            param, = [x for x in items if x['kind'] == 'parameter']
            assert param['parameter'] == 'ДатаКонца' and param['enabled'] is enabled, param
            groups = [x for x in items if x['kind'] == 'structure']
            assert len(groups) == (2 if enabled else 1), groups
            assert any('Граница' in x.get('group_fields', []) for x in groups) == enabled, groups

    async def setup(mode):
        ok = await read('execute_code', execution_context='client',
                        code=f'Результат = КонтрольИзмененияСКД("{mode}");')
        assert ok in (True, 'true'), mode

    async def inspect():
        if focus:
            prior = await focus()
        result = await read('inspect_form', instance_id=instance, dcs_source='report')
        if focus:
            assert prior == await focus(), 'Report inspection changed the active window or focus'
        return result

    validate(before, False)
    try:
        await setup('changed')
        validate(await inspect(), True)
        await setup('conflict')
        conflict = await inspect()
        assert conflict['composition']['reason'] == 'composition_failed'
        assert conflict['composition']['status'] == 'not_checked' and len(conflict['sections']) == 3
        assert '2025-01' not in str(conflict) and 'Совпадают значения' not in str(conflict)
    finally:
        await setup('reset')
    validate(await inspect(), False)
    print('PASS: date parameter, grouping, conflict, reset', flush=True)


async def check(url, links, options, pid, preflight=None):
    legacy = options.legacy
    async with streamablehttp_client(url) as streams, ClientSession(*streams[:2]) as client:
        await client.initialize()
        requested = {'inspect_document', 'compare_objects', 'analyze_query', 'get_background_jobs',
                     'explain_access', 'inspect_form'}

        async def call(name, **args):
            response = await client.call_tool(name, args)
            if response.isError:
                raise AssertionError((name, response.content[0].text[:160]))
            result = response.structuredContent
            if result is None:
                result = json.loads(response.content[0].text)
            return result.get('result', result)

        async def read(name, **args):
            reply = await call(name, **args)
            assert reply.get('success'), (name, reply.get('error'))
            return reply['data']

        if preflight is not None:
            await preflight(options, call, read)
        assert await read('execute_query', query='ВЫБРАТЬ 42 КАК Ответ') == [{'Ответ': 42}]
        for _ in range(20):
            names = {t.name for t in (await client.list_tools()).tools}
            if legacy or requested <= names:
                break
            await asyncio.sleep(.5)
        print('Advertised', sorted(requested & names), flush=True)
        if legacy:
            assert not (requested & names)
            print('Legacy PASS', flush=True)
            return
        assert requested <= names, requested - names
        documents = dict(tables=['СписокНоменклатуры'], registers=[dict(
            name='РегистрНакопления.ОстаткиНоменклатуры', dimensions=['Номенклатура'], resources=['Количество'])])
        first = await read('inspect_document', link=links[0], **documents)
        source = 'Документ.ПриходнаяНакладная'
        top = f'ВЫБРАТЬ ПЕРВЫЕ 1 Д.Ссылка ИЗ {source} КАК Д УПОРЯДОЧИТЬ ПО Д.Дата'
        flags = await read('execute_query', query=(
            f'ВЫБРАТЬ Д.Проведен, Д.ПометкаУдаления ИЗ {source} КАК Д ГДЕ Д.Ссылка В ({top})'))
        count = await read('execute_query', query=(
            f'ВЫБРАТЬ КОЛИЧЕСТВО(*) КАК Строк ИЗ {source}.СписокНоменклатуры КАК Д ГДЕ Д.Ссылка В ({top})'))
        movements = await read('execute_query', query=(
            'ВЫБРАТЬ Д.Активность, Д.ВидДвижения = ЗНАЧЕНИЕ(ВидДвиженияНакопления.Расход) КАК Расход, '
            'Д.Номенклатура, Д.Количество ИЗ РегистрНакопления.ОстаткиНоменклатуры КАК Д '
            f'ГДЕ Д.Регистратор В ({top})'))
        assert flags == [{'Проведен': False, 'ПометкаУдаления': False}] and count == [{'Строк': 2}]
        assert not first['sections'][0]['posted'] and not first['sections'][0]['deleted']
        assert sorted((r['Активность'], r['Расход'], r['Количество']) for r in movements) == [
            (True, False, 3), (True, True, 8)]
        print('Bytes 1 summary / 3 controls', size(first), sum(map(size, [flags, count, movements])), flush=True)
        register = documents['registers'][0]
        details = await read('inspect_document', link=links[0], expected_version=first['scope']['version'],
                             registers=[dict(register, details=['Активность', 'Количество'])])
        assert details['sections'][1]['unit_status'] == 'unknown'
        assert [r['Количество'] for r in details['sections'][1]['details']] == ['n:8', 'n:3']
        bad = await read('inspect_document', link=links[0], registers=[dict(register, unit_field='НеСуществует')])
        assert bad['coverage'] == 'partial' and bad['sections'][1]['status'] == 'error'
        cut = await read('inspect_document', link=links[0], limit=1, **documents)
        assert cut['truncated'] and cut['coverage'] == 'partial'
        second = await read('inspect_document', link=links[1], **documents)
        def totals(data):
            assert data['coverage'] == 'complete' and data['sections'][1]['count'] == 2, (
                data['coverage'], data['warnings'], [(s['status'], s.get('reason')) for s in data['sections']])
            return sorted((g['active'], g['direction'], g['totals']['Количество']) for g in data['sections'][2]['groups'])
        print('Movements', totals(first), totals(second), flush=True)
        assert totals(first) == [(True, 'expense', '8'), (True, 'receipt', '3')]
        assert totals(second) == [(False, 'expense', '2')]
        if options.units:
            original = dict(register, unit_field='Единица')
            other = dict(original, name='РегистрНакопления.КонтрольныеОстатки')
            combined = await read('inspect_document', link=links[0], registers=[original, other])
            assert combined['coverage'] == 'complete'
            left, right = (s['groups'] for s in combined['sections'][1:])
            assert sorted((g['active'], g['direction'], g['totals']['Количество']) for g in left + right) == [
                (False, 'expense', '2'), (True, 'expense', '8'), (True, 'receipt', '3')]
            assert len({g['keys']['Единица'] for g in left + right}) == 1
            mixed = await read('inspect_document', link=links[4], registers=[other])
            groups = mixed['sections'][1]['groups']
            assert len({g['keys']['Единица'] for g in groups}) == 2
            assert sorted(g['totals']['Количество'] for g in groups) == ['2', '4']
            print('Two registers, common unit and distinct units OK', flush=True)
        empty = await read('inspect_document', link=links[2], **documents)
        assert empty['sections'][2]['status'] == 'empty'
        stale = await read('inspect_document', link=links[0], expected_version='changed', **documents)
        assert stale['coverage'] == 'partial' and stale['sections'][0]['reason'] == 'version_changed'
        fields = dict(fields=['Номенклатура', 'Количество', 'Цена'], table='СписокНоменклатуры',
                      match='key', key=['Номенклатура'])
        pair = dict(mode='live', left=links[0], **fields)
        equal = await read('compare_objects', right=links[1], limit=2, **pair)
        assert equal['sections'][0]['equal'] and equal['sections'][0]['matched'] == 2
        for index, delta in [(2, '-2'), (4, '0.01')]:
            res = await read('compare_objects', right=links[index], **pair)
            assert res['sections'][0]['examples'][0]['changes'][0]['delta'] == delta
        for index, limit, code in [(1, 1, 'incomplete_side'), (3, 4, 'duplicate_key')]:
            assert (await call('compare_objects', right=links[index], limit=limit, **pair))['error'] == code
        capture = await read('compare_objects', mode='capture', right=links[0], **fields)
        res = await read('compare_objects', mode='baseline', right=links[0], baseline=capture['baseline'], **fields)
        assert res['sections'][0]['equal']
        for changed in [dict(right=links[1]), dict(right=links[0], fields=['Номенклатура', 'Количество'])]:
            res = await call('compare_objects', mode='baseline', baseline=capture['baseline'], **(fields | changed))
            assert res['error'] == 'baseline_mismatch'
        res = await read('compare_objects', mode='live', left=links[0], right=links[1], register=register['name'],
                         fields=['Номенклатура', 'Активность', 'ВидДвижения', 'Количество'], match='multiset')
        assert (res['sections'][0]['removed'], res['sections'][0]['added']) == (2, 1)
        pair.pop('key')
        pair['match'] = 'multiset'
        delta = await read('compare_objects', right=links[3], **pair)
        assert delta['sections'][0]['added'] == 1 and not delta['sections'][0]['equal']
        print('Comparison OK', flush=True)
        batch = ';'.join([rows(120), rows(147), 'УНИЧТОЖИТЬ ВТ120', 'ВЫБРАТЬ Т.Н ИЗ ВТ147 КАК Т'])
        data = await read('analyze_query', query=batch)
        assert [(s['operation'], s.get('rows')) for s in data['sections']] == [
            ('create', 120), ('create', 147), ('drop', None), ('select', 147)]
        error = await call('analyze_query', query='ВЫБРАТЬ &НеЗадан КАК Сумма')
        assert not error['success'] and 'НеЗадан' not in str(error)
        print('Batch OK', error['error'], flush=True)
        rights = await read('explain_access', metadata_object='Справочник.Номенклатура',
                            roles_filter=['МВППолныеПрава', 'Отсутствует'],
                            rights_filter=['Чтение', 'НетТакогоПрава', 'Проведение'])
        assert [p['status'] for p in rights['sections'][0]['checks']] == ['allowed', 'error', 'not_applicable']
        assert rights['sections'][1]['checks'][0]['status'] == 'not_checked'
        jobs = await read('get_background_jobs', start='2026-12-30T00:00:00',
                          end='2027-01-01T00:00:00', method='Пример.Метод')
        assert jobs['sections'][0]['status'] == 'empty' and jobs['coverage'] == 'unknown'
        print('Rights and jobs OK', flush=True)
        async def focus():
            # A remote client has no local PID. In both cases also check
            # the current control inside the disposable 1C session.
            windows = await window_focus(pid) if pid is not None else (None, None)
            state = await read('execute_code', execution_context='client', code=(
                'ОкноТеста = АктивноеОкно(); ПозицияТеста = 0; Результат = ""; '
                'Для Каждого ОкноПроверки Из ПолучитьОкна() Цикл ПозицияТеста = ПозицияТеста + 1; '
                'Если ОкноПроверки = ОкноТеста Тогда Результат = Строка(ПозицияТеста); '
                'Для Каждого ФормаТеста Из ОкноПроверки.Содержимое Цикл '
                'Если ТипЗнч(ФормаТеста) = Тип("ФормаКлиентскогоПриложения") Тогда '
                'Результат = Результат + "/" + ФормаТеста.ИмяФормы; '
                'Если ФормаТеста.ТекущийЭлемент <> Неопределено Тогда '
                'Результат = Результат + ":" + ФормаТеста.ТекущийЭлемент.Имя; КонецЕсли; '
                'КонецЕсли; КонецЦикла; Прервать; КонецЕсли; КонецЦикла;'))
            assert state and '/' in state, 'No active 1C form in the test session'
            return *windows, state

        before = await focus()
        forms = await read('inspect_form')
        assert forms['scope']['session'] == rights['scope']['session'], 'different sessions'
        print('Forms', len(forms['sections']), flush=True)
        visibility, list_filters = [], []
        report_case = None
        stale_path = options.stand / 'previous-instance.txt'
        if stale_path.exists():
            stale = await call('inspect_form', instance_id=stale_path.read_text())
            assert stale.get('error') == 'instance_unavailable'
        stale_path.write_text(forms['sections'][0]['instance_id'])
        for node in forms['sections']:
            for prefix, kind in [('Справочник.Номенклатура.', 'list'), ('ВнешнийОтчет.DiagnosticReport.', 'report')]:
                if not node['name'].startswith(prefix):
                    continue
                layers = await read('inspect_form', instance_id=node['instance_id'], dcs_source=kind)
                assert layers['coverage'] == 'partial' and layers['scope']['effective_settings'] == 'not_checked'
                assert layers['scope']['session'] == rights['scope']['session']
                assert 'DCS-control' not in str(layers) and '0c41857c' not in str(layers).lower()
                print('DCS', kind, [(s['status'], [i['kind'] for i in s.get('items', [])])
                                    for s in layers['sections']], flush=True)
                assert len(layers['sections']) == 3
                probe = forms['test_dcs'][kind]
                assert probe['composer']['effective'] == 'unavailable'
                assert len(layers['sections'][2]['items']) == probe['composer']['ПользовательскиеНастройки']
                if kind == 'report':
                    report_case = (node['instance_id'], layers)
                    assert {'structure', 'parameter'} <= {i['kind'] for i in layers['sections'][0]['items']}
                else:
                    list_filters.append([i.get('field') for i in layers['sections'][1]['items']])
                    assert layers['composition']['source'] == 'composer_copy'
                    assert [i.get('field') for i in layers['composition']['items']] == list_filters[-1]
            if node['name'].endswith('ПодробностиЗаписиЖурнала'):
                tree = await read('inspect_form', instance_id=node['instance_id'], element='КонтрольнаяКнопка')
                field, parent = tree['sections']
                assert field['Видимость'] and field['parent'] == parent['name'] == 'ШапкаЗаписи'
                missing = await call('inspect_form', instance_id=node['instance_id'], element='НетТакогоЭлемента')
                assert missing['error'] == 'element_unavailable'
                visibility.append(parent['Видимость'])
                for item in tree['sections']:
                    assert set(item) <= {'name', 'type', 'status', 'Видимость', 'Доступность', 'ТолькоПросмотр',
                                         'ПутьКДанным', 'parent', 'parent_status'}
        if options.fixture:
            assert sorted(visibility) == [False, True] and 'ambiguous_instance' in forms['warnings']
            print('Lists, fixed filters:', len(list_filters), [len(f) for f in list_filters], flush=True)
            if options.units:
                org = (options.stand / 'cfg/Catalogs/Организации.xml').is_file()
                assert forms['test_dcs']['organization_count'] == (2 if org else 0)
                base = ['Организация'] if org else []
                assert report_case and len(list_filters) == 2
                assert sorted(sorted(x) for x in list_filters) == sorted([base, sorted(base + ['Наименование'])])
        assert (await read('inspect_form'))['sections'] == forms['sections']
        after = await focus()
        assert before[0] == after[0], f'1C thread focus changed: {before[0]} -> {after[0]}'
        assert before[1] == after[1], 'Windows foreground window changed'
        assert before[2] == after[2], 'Active 1C window or control changed'
        print('Active 1C window and current controls unchanged', flush=True)
        # Editing the fixture is a separate action. Measure focus around the reads only.
        if options.fixture and options.units:
            await check_report(read, *report_case, focus=focus)
            assert (await read('inspect_form'))['sections'] == forms['sections']
        if options.route in ('http', 'file'):
            db_path = options.stand / f'1C-MCP-Toolkit-monitor-{urlparse(url).port}' / 'calls.sqlite3'
            with sqlite3.connect(db_path.resolve(strict=True).as_uri() + '?mode=ro', uri=True) as db:
                records = [json.loads(row[0]) for row in db.execute("SELECT record FROM calls WHERE tool='analyze_query'")]
            assert len(records) == len({r['Job'] for r in records}) == 2
            assert all(r['Order'].count('dispatched') == 1 for r in records)
            assert 'НеЗадан' not in str(records) and 'ВТ147' not in str(records)
            print('Batch monitor', [r['Outcome'] for r in records], flush=True)
        print('PASS', flush=True)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('stand', type=Path)
    parser.add_argument('epf', type=Path)
    parser.add_argument('route', choices=['http', 'file', 'python', 'python-file', 'embedded'])
    parser.add_argument('--exe', type=Path)
    parser.add_argument('--python-root', type=Path, default=ROOT, help='A clean copy for mixed versions')
    parser.add_argument('--legacy', action='store_true')
    parser.add_argument('--units', action='store_true', help='Check the optional two-register stand and DCS cases')
    parser.add_argument('--fixture', action='store_true', help='Require both test-only forms')
    args = parser.parse_args()
    if not __debug__ or args.stand.resolve().parent != ROOT / '.local' or not args.stand.name.startswith('catalog-session-'):
        raise ValueError('Use a disposable stand')
    links = json.loads((args.stand / 'links.json').read_text(encoding='utf-8-sig'))
    print('Route', args.route, flush=True)
    asyncio.run(run(SimpleNamespace(**vars(args), reads=False),
                    verify=lambda url, pid: check(url, links, args, pid)))
