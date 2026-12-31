"""Check two thin clients in an RLS fixture, or job history on a separate test stand."""
import argparse
import asyncio
from contextlib import AsyncExitStack
import json
import os
from pathlib import Path
import subprocess
import httpx

from run import ROOT, ClientSession, streamablehttp_client
from catalog_stand import form, free_port, ready


async def call(client, name, **params):
    r = await client.call_tool(name, params)
    assert not r.isError, name
    result = r.structuredContent or json.loads(r.content[0].text)
    return result.get('result', result)


async def read(client, name, **params):
    response = await call(client, name, **params)
    assert response.get('success'), (name, response.get('error'))
    return response['data']


async def check_history(client):
    async def server(expression):
        return await read(client, 'execute_code', execution_context='server', code='Результат = ' + expression + ';')

    start = await server('XMLСтрока(ТекущаяДата() - 1)')
    expected = {}
    for flag, state in [('Ложь', 'completed'), ('Истина', 'failed')]:
        # Setup is separate from the read-only tool. The fixture has no schedule or business logic.
        job = await server(f'КонтрольИсторииToolkit.ПодготовитьЗапуск({flag})')
        expected[state] = job
        for _ in range(30):
            await asyncio.sleep(.5)
            status = await server('ФоновыеЗадания.ПолучитьФоновыеЗадания(Новый Структура('
                                  f'"УникальныйИдентификатор", Новый УникальныйИдентификатор("{job}")))[0].Состояние '
                                  '= СостояниеФоновогоЗадания.' + ('Завершено' if state == 'completed' else 'ЗавершеноАварийно'))
            if status in (True, 'true'):
                break
        else:
            raise TimeoutError(state)
        print('Control job', state, flush=True)
        await asyncio.sleep(1)
    params = dict(start=start, end=await server('XMLСтрока(ТекущаяДата() + 1)'),
                  method='КонтрольИсторииToolkit.ПустойОбработчик', limit=1)
    seen = {}
    for offset in (0, 1):
        result = await read(client, 'get_background_jobs', offset=offset, **params)
        assert result['coverage'] == 'unknown' and result['scope']['end_exclusive'] == params['end']
        assert 'КонтрольныйТекстОшибки' not in str(result)
        page = result['sections'][0]
        assert page['visible_count'] == 2 and len(page['rows']) == 1
        row = page['rows'][0]
        seen[row['state']] = row['id']
        assert page['last_success']['id'] == expected['completed']
        assert page['last_error']['id'] == expected['failed']
        assert page['last_success']['end'] < page['last_error']['end']
        assert page['last_error']['error'] == 'execution_failed'
    assert seen == expected
    filtered = await read(client, 'get_background_jobs', state='failed', **params)
    section = filtered['sections'][0]
    assert section['visible_count'] == 1 and 'last_success' not in section
    print('PASS: real success, later failure, two pages, state filter, error text withheld')


async def test(stand, epf, history):
    if (not __debug__ or stand.parent != (ROOT / '.local').resolve()
            or not stand.name.startswith('catalog-session-') or not (stand / 'links.json').is_file()):
        raise ValueError('Expected an isolated diagnostics stand')
    if history:
        module = stand / 'cfg/CommonModules/КонтрольИсторииToolkit/Ext/Module.bsl'
        assert module.read_bytes() == Path(__file__).with_name('history.bsl').read_bytes()
    else:
        role = stand / 'cfg/Roles/ToolkitПроверкаЧтения/Ext/Rights.xml'
        assert 'ДАТАВРЕМЯ(2025' in role.read_text(encoding='utf-8-sig')
    links = json.loads((stand / 'links.json').read_text(encoding='utf-8-sig'))
    subprocess.run(['pwsh', '-NoProfile', '-File', ROOT / 'go-proxy/channel_preflight.ps1',
                    '-Stand', stand], check=True)
    os.environ['LOCALAPPDATA'] = str(stand)
    async with AsyncExitStack() as stack:
        async def connect(channel, user):
            # A proxy requires DataAdministration for the shared database identity.
            # These disposable users have separate embedded listeners on localhost.
            port = free_port()
            http = f'http://127.0.0.1:{port}'
            limited = user == 'ToolkitLimited'
            proc = stack.enter_context(form(stand, epf, 'qa1', channel, None, user=user, embedded_port=port,
                                            visible=limited, startup_dialogs=limited))
            await ready(port, proc)
            async with httpx.AsyncClient(trust_env=False) as monitor:
                for _ in range(40):
                    if (await monitor.get(http + '/health')).status_code == 200:
                        break
                    await asyncio.sleep(.25)
                else:
                    raise TimeoutError(channel)
            streams = await stack.enter_async_context(streamablehttp_client(http + '/mcp'))
            client = await stack.enter_async_context(ClientSession(*streams[:2]))
            await client.initialize()
            check = await read(client, 'execute_code', execution_context='server', code=(
                'У = ПользователиИнформационнойБазы.ТекущийПользователь(); '
                f'Результат = У.Имя = "{user}" И Не У.ЗащитаОтОпасныхДействий.ПредупреждатьОбОпасныхДействиях '
                f'И СтрНайти(НРег(СтрокаСоединенияИнформационнойБазы()), "{str(stand / "qa1").lower()}") > 0;'))
            assert check in (True, 'true')
            print(user, 'confirmed, warning off', flush=True)
            return client

        full = await connect('diagfull', 'MVPTester')
        if history:
            return await check_history(full)
        limited = await connect('diaglimited', 'ToolkitLimited')
        params = dict(metadata_object='Документ.ПриходнаяНакладная',
                      roles_filter=['ToolkitПроверкаЧтения'], rights_filter=['Чтение', 'Изменение'])
        first = await read(full, 'explain_access', user_name='ToolkitLimited', **params)
        second = await read(limited, 'explain_access', **params)
        for reply in (first, second):
            assert reply['scope']['record_and_ui'] == 'not_checked'
            assert [c['status'] for c in reply['sections'][0]['checks']] == ['allowed', 'denied']
        other = first['sections'][1]
        assert other['name'] == 'requested_user' and other['checks'][0]['status'] == 'allowed', other
        assert first['scope']['session'] != second['scope']['session']
        forms = []
        for client, reply, count in ((full, first, 1), (limited, second, 0)):
            # The fixture generates one document for each timestamp. No values or links in output.
            for sec, expected in ((2, 1), (4, count)):
                result = await read(client, 'execute_query', query=(
                    'ВЫБРАТЬ РАЗРЕШЕННЫЕ 1 КАК Видна ИЗ Документ.ПриходнаяНакладная КАК Д '
                    f'ГДЕ Д.Дата = ДАТАВРЕМЯ(2025, 1, 15, 12, 0, {sec})'))
                assert len(result) == expected, (sec, len(result))
            opened = await read(client, 'inspect_form')
            assert opened['scope']['session'] == reply['scope']['session']
            assert opened['sections']
            forms.append(opened['sections'][0]['instance_id'])
        assert forms[0] != forms[1]
        for client, foreign in ((full, forms[1]), (limited, forms[0])):
            assert (await call(client, 'inspect_form', instance_id=foreign)).get('error') == 'instance_unavailable'
        data = await read(limited, 'inspect_document', link=links[1], registers=[
            dict(name='РегистрНакопления.' + name, resources=['Количество'])
            for name in ['КонтрольныеОстатки', 'ОстаткиНоменклатуры', 'КонтрольныеОбороты']])
        assert [s['status'] for s in data['sections']] == ['ok', 'empty', 'denied', 'unsupported']
        assert data['coverage'] == 'partial' and 'groups' not in data['sections'][2]
        print('PASS: same database, two sessions, visible 1/1 and 1/0, foreign forms rejected, mixed registers')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    for arg in ('stand', 'epf'):
        parser.add_argument(arg, type=Path)
    parser.add_argument('--history', action='store_true', help='Use the -HistoryCases fixture instead of -AccessCases')
    args = parser.parse_args()
    asyncio.run(test(args.stand.resolve(strict=True), args.epf.resolve(strict=True), args.history))
