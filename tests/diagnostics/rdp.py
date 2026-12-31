"""Run the diagnostic suite on one already open, preflighted RDP fixture."""
import argparse
import asyncio
import json
from pathlib import Path
import re

from run import ROOT, check, check_report, ClientSession, streamablehttp_client


def target(args):
    if not __debug__ or args.stand.parent != (ROOT / '.local').resolve():
        raise ValueError('Only a local disposable stand is allowed')
    if not re.fullmatch(r'catalog-session-[a-zA-Z0-9-]+', args.stand.name):
        raise ValueError('Unexpected stand name')
    if not 1024 <= args.port <= 65535 or not re.fullmatch(r'test[a-z0-9-]{1,56}', args.channel):
        raise ValueError('Expected a separate test channel on a local proxy')
    db = args.stand / args.database
    if db.resolve(strict=True) != db or not (db / '1Cv8.1CD').is_file():
        raise ValueError('Expected a local copy of the training database')
    return f'http://127.0.0.1:{args.port}/mcp?channel={args.channel}'


async def verify_client(args, call, read):
    status = await call('get_channel_status')
    assert status['transport'] == 'file' and status['channel'] == args.channel
    if args.route == 'file':
        assert status['session_count'] == 1 and status['can_dispatch']
    else:
        # A configured Python bridge can have no receipt yet. Only the verified
        # reply below establishes that this test client is actually present.
        assert status['registration'] == 'configured' and status['presence']['state'] in ('unknown', 'fresh')
    db = args.stand / args.database
    path = rf'\\tsclient\{db.drive[0]}\{db.relative_to(db.anchor)}'.lower()
    identity = await read('execute_code', execution_context='server', code=(
        'У = ПользователиИнформационнойБазы.ТекущийПользователь(); '
        'Результат = У.Имя = "MVPTester" И Не У.ЗащитаОтОпасныхДействий.ПредупреждатьОбОпасныхДействиях '
        f'И СтрНайти(НРег(СтрокаСоединенияИнформационнойБазы()), "{path}") > 0;'))
    assert identity in (True, 'true')
    assert await read('execute_code', execution_context='client', code='Результат = СборкаToolkit;') == args.build
    print('Verified redirected database, test account, protection and build', args.build, flush=True)


async def fixture_check(url, args):
    """Exercise one UI case without replaying a batch."""
    from access import call, read

    async with streamablehttp_client(url) as streams, ClientSession(*streams[:2]) as client:
        await client.initialize()
        await verify_client(args, lambda *a, **kw: call(client, *a, **kw),
                            lambda *a, **kw: read(client, *a, **kw))
        before = await read(client, 'inspect_form')
        assert 'test_dcs' in before
        if args.dcs:
            assert before['test_dcs']['organization_count'] == 2
            filters = []
            reports = 0
            for item in before['sections']:
                if item['name'].startswith('Справочник.Номенклатура.'):
                    kind = 'list'
                elif item['name'].startswith('ВнешнийОтчет.DiagnosticReport.'):
                    kind = 'report'
                else:
                    continue
                data = await read(client, 'inspect_form', instance_id=item['instance_id'], dcs_source=kind)
                assert data['scope']['session'] == before['scope']['session']
                assert data['scope']['effective_settings'] == 'not_checked'
                assert 'DCS-control' not in str(data) and '0c41857c' not in str(data).lower()
                if kind == 'report':
                    await check_report(lambda *a, **kw: read(client, *a, **kw), item['instance_id'], data)
                    reports += 1
                else:
                    fields = sorted(i['field'] for i in data['sections'][1]['items'])
                    assert sorted(i['field'] for i in data['composition']['items']) == fields
                    filters.append(fields)
            assert sorted(filters) == [['Наименование', 'Организация'], ['Организация']] and reports == 1
            assert (await read(client, 'inspect_form'))['sections'] == before['sections']
            print('PASS: distinct organizations, two filters vs one, report changes and reset, same open forms')
            return
        ids = {s['instance_id'] for s in before['sections'] if s['name'].endswith('.ПодробностиЗаписиЖурнала')}
        assert len(ids) == 2
        closed = await read(client, 'execute_code', execution_context='client', code=(
            'Результат = Ложь; Для Каждого Пример Из СнимокДоступныхФормЗахвата().Формы Цикл '
            'Если СтрЗаканчиваетсяНа(Пример.ИмяФормы, ".ПодробностиЗаписиЖурнала") '
            'И Пример.Элементы.Найти("КонтрольнаяКнопка") <> Неопределено '
            'И Не Пример.Элементы.ШапкаЗаписи.Видимость Тогда '
            'Пример.Закрыть(); Результат = Истина; Прервать; КонецЕсли; КонецЦикла;'))
        assert closed in (True, 'true')
        after = await read(client, 'inspect_form')
        assert after['scope']['session'] == before['scope']['session']
        remaining = {s['instance_id'] for s in after['sections']}
        assert len(remaining & ids) == 1 and len(remaining) == len(before['sections']) - 1
        gone, = ids - remaining
        assert (await call(client, 'inspect_form', instance_id=gone))['error'] == 'instance_unavailable'
        print('PASS: closed fixture rejected, twin still present in same session')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('stand', type=Path)
    parser.add_argument('database', choices=['qa1', 'qa2'])
    parser.add_argument('route', choices=['file', 'python-file'])
    parser.add_argument('port', type=int)
    parser.add_argument('channel')
    parser.add_argument('build')
    parser.add_argument('--units', action='store_true')
    parser.add_argument('--fixture', action='store_true')
    subset = parser.add_mutually_exclusive_group()
    subset.add_argument('--closed-form', action='store_true', help='Only the post-suite closed-instance test')
    subset.add_argument('--dcs', action='store_true', help='Only the two organization filters and report tests')
    parser.set_defaults(legacy=False)
    args = parser.parse_args()
    args.stand = args.stand.resolve(strict=True)
    url = target(args)
    links = json.loads((args.stand / 'links.json').read_text(encoding='utf-8-sig'))
    if args.closed_form or args.dcs:
        if not args.fixture:
            parser.error('The UI tests require --fixture')
        asyncio.run(fixture_check(url, args))
    else:
        asyncio.run(check(url, links, args, None, preflight=verify_client))
