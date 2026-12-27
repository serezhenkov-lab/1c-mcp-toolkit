"""Replay independent offline choices on matching, fresh local MCP sessions."""
import json
import secrets
import time

from catalog_discovery_runtime import TASKS, digest, dump, offer, snapshot, trials
from profile_runtime import CLIENT, call, session


def read_plan(root, tools):
    choices = []
    signature = digest(tools)
    for trial, task, mode in trials():
        data = json.loads((root / f'final-{trial}.json').read_text(encoding='utf-8'))
        if (data['task'], data['mode'], data['digest']) != (task, mode, signature):
            raise ValueError('different route, task or catalog in trial ' + trial)
        groups = data['groups']
        if mode == 'full' and groups:
            raise ValueError('search in full mode')
        actual = list(tools) if mode == 'full' else [
            name for key in groups for name in offer(tools, enabled=True, requested=key)]
        if sorted(actual) != sorted(data['exposed']):
            raise ValueError('unexpected visible names')
        names = data['names']
        expected = TASKS[task][1]
        choices.append(dict(trial=trial, task=task, mode=mode, names=names,
                            first=bool(names) and names[0] == expected[0] and names[0] in actual,
                            allowed=names == expected and set(names).issubset(actual),
                            repeats=len(names)-len(set(names)), searches=len(groups),
                            groups=groups, bytes=data['bytes'], selection_ms=data['selection_ms']))
    return choices


async def execute(client, row):
    """Only the fixed, predeclared fixture input may reach 1C."""
    commands = iter(row['names'])

    async def step(**args):
        name = next(commands)
        row['calls'] += 1
        answer = await call(client, name, **args)
        if answer.get('success') is False:
            raise ValueError('application failure in ' + name)
        return answer

    task = row['task']
    if task == 'query':
        answer = await step(query='ВЫБРАТЬ 42 КАК Ответ')
        return answer.get('data') == [{'Ответ': 42}]
    if task == 'metadata':
        answer = await step()
        rows = answer.get('data')
        return bool(rows) and isinstance(rows, list) and all('Тип' in item and 'Количество' in item for item in rows)
    if task == 'code':
        answer = await step(execution_context='server', code='Результат = 40 + 2;')
        return str(answer.get('data')) == '42'
    if task == 'debug':
        status = await step()
        return status.get('available') is True and not status.get('attached')
    if task != 'measure':
        raise ValueError('unregistered task')
    # The owner is already attached by the fixture. Cleanup is independent
    # of the choice, even when the result cannot be validated.
    await call(client, 'debug_attach')
    mid = None
    try:
        start = await step(include_server=True, scenario='Catalog', timeout_seconds=60)
        mid = start['measurement_id']
        reply = await step(execution_context='client', code='Результат = PilotClient.ПроверитьСервер();')
        profile = await step(measurement_id=mid)
        return (reply['data'].strip('"') == 'PILOT-CLIENT:42/TEST-SERVER:2/TEST-SERVER:4/TEST-SERVER:6'
                and not profile['partial'] and profile['all_targets_received']
                and any(r['module']['object_id'] == CLIENT and r['line'] == 18 and r['count'] == 3
                        for r in profile['rows']))
    finally:
        try:
            if mid:
                await call(client, 'debug_measure_clear', measurement_id=mid)
        finally:
            await call(client, 'debug_detach')
        if mid:
            await call(client, 'debug_measure_delete', measurement_id=mid)


async def compare(url, sse, plan, out, tools, initial):
    choices = read_plan(plan, tools)
    # Reverse each pair on SSE. These are replays of the same model
    # decisions and may not be counted as new independent selections.
    if sse:
        choices = [choices[i ^ 1] for i in range(len(choices))]
    signature = digest(tools)
    result = dict(catalog=signature, protocol='SSE' if sse else 'Streamable HTTP', rows=[])
    for row in choices:
        headers = {'X-Toolkit-Profile-Key': secrets.token_hex(32)}
        row.update(calls=0, status_polls=0, errors=0, changed=False, solved=False)
        async with session(url, headers, sse=sse) as client:
            async def stable():
                status = await call(client, 'get_channel_status')
                row['status_polls'] += 1
                current = await snapshot(client)
                return digest(current) == signature and all(
                    initial.get(k) == status.get(k) for k in
                    ('transport', 'database_id', 'channel', 'proxy_version', 'current_transport'))
            if not await stable():
                row['changed'] = True
            elif row['allowed']:
                started = time.perf_counter_ns()
                try:
                    row['solved'] = bool(await execute(client, row))
                except (RuntimeError, KeyError, ValueError, TypeError) as exc:
                    row['errors'] += 1
                    row['failure'] = type(exc).__name__
                row['execution_ms'] = round((time.perf_counter_ns() - started) / 1e6, 1)
                if not await stable():
                    row['changed'] = True
        result['rows'].append(row)
        print(row['trial'], row['mode'], row['task'], 'solved', row['solved'],
              'calls', row['calls'], 'changed', row['changed'], 'errors', row['errors'], flush=True)
        (out / 'trials.json').write_text(dump(result), encoding='utf-8')
        if row['changed']:
            raise RuntimeError('route or catalog changed during comparison')
    if any(r['errors'] or (r['allowed'] and not r['solved']) for r in choices):
        raise RuntimeError('unexpected application result, check trial log')
