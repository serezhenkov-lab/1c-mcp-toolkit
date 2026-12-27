"""Client-only discovery comparison on the disposable HTTP DebugMcpPilot stand.

Without TOOLKIT_DISCOVERY_PLAN the --discovery stand records an offer and exits.
A plan is just a set of selected names. Only fixed test cases below may execute.
No server settings, registry entries or default discovery behavior are changed.
"""
import hashlib
import json
import os
from pathlib import Path
from importlib.metadata import version

from profile_runtime import call, check_identity, session

ROOT = Path(__file__).resolve().parents[1]
STANDS = ROOT / '.local' / 'parity093'
GROUPS = {'base': 'Основные', 'debug': 'Отладка', 'measure': 'Замеры'}
TASKS = {
    'query': ('Получить одну строку запросом 1С «ВЫБРАТЬ 42 КАК Ответ».', ['execute_query']),
    'metadata': ('Получить сводку по типам метаданных основной конфигурации.', ['get_metadata']),
    'code': ('Однократно вычислить на сервере 1С фрагмент «Результат = 40 + 2;» и вернуть значение сразу, без опроса операции.', ['execute_code']),
    'debug': ('Узнать, есть ли доступная цель отладки, без присоединения к ней.', ['debug_status']),
    'measure': ('Отладчик уже присоединён. Начать замер с серверными строками, выполнить на клиенте '
                '«Результат = PilotClient.ПроверитьСервер();», остановить этот замер с получением его строк. '
                'Очистку и отсоединение делает стенд.', ['debug_measure_start', 'execute_code', 'debug_measure_stop']),
}


def dump(obj):
    return json.dumps(obj, ensure_ascii=False, sort_keys=True, separators=(',', ':'), allow_nan=False)


def digest(obj):
    return hashlib.sha256(dump(obj).encode()).hexdigest()


def group(name):
    if name.startswith('debug_measure_'):
        return 'measure'
    return 'debug' if name.startswith('debug_') else 'base'


def offer(tools, *, enabled=False, supports=True, requested=None):
    if not enabled or not supports:
        return tools
    if requested is None:
        return GROUPS
    if requested not in GROUPS:
        raise ValueError('unknown discovery group')
    return {k: v for k, v in tools.items() if group(k) == requested}


def trials():
    for i, task in enumerate(TASKS):
        for j, mode in enumerate(('full', 'search') if i % 2 == 0 else ('search', 'full')):
            yield f'{i*2+j+1:02}', task, mode


def directory(name):
    import re
    if not re.fullmatch(r'http-[a-z0-9_]+', name):
        raise ValueError('expected an isolated stand')
    d = STANDS / name / 'result'
    if d.resolve(strict=True) != d:
        raise ValueError('unexpected result path')
    return d


async def snapshot(client):
    result = await client.list_tools()
    if result.nextCursor or len(result.tools) != 37:
        raise RuntimeError('unexpected publication size or continuation')
    tools = {t.name: t.model_dump(mode='json', by_alias=True, exclude_none=True) for t in result.tools}
    if len(tools) != len(result.tools):
        raise RuntimeError('duplicate name')
    return tools


def verify(tools):
    for enabled, supports in [(False, True), (True, False), (False, False)]:
        assert offer(tools, enabled=enabled, supports=supports) == tools
    combined = {}
    for key in GROUPS:
        part = offer(tools, enabled=True, requested=key)
        assert part and not (combined.keys() & part.keys())
        combined.update(part)
    assert combined == tools


async def pilot(url, *, sse, work):
    if not __debug__ or work.resolve() != STANDS / work.name:
        raise RuntimeError('expected an isolated local stand with assertions')
    out = directory(work.name)
    async with session(url, sse=sse) as client:
        await check_identity(client)
        tools = await snapshot(client)
        verify(tools)
        status = await call(client, 'get_channel_status')
        assert status['transport'] == 'http' and status.get('database_id')
    (out / 'offer.json').write_text(dump(tools), encoding='utf-8')
    print('Verified catalog', digest(tools), 'client', version('mcp'),
          'groups', [sum(group(k) == g for k in tools) for g in GROUPS], flush=True)
    plan = os.environ.get('TOOLKIT_DISCOVERY_PLAN')
    if plan:
        from discovery_trials import compare
        await compare(url, sse, directory(plan), out, tools, status)
