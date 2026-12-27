"""Validate a matched pair of isolated TASK-058 replays; print aggregate metrics."""
import argparse
import json
from statistics import median

from catalog_discovery_runtime import digest, directory, dump, offer, verify
from discovery_trials import read_plan


def read(path):
    return json.loads(path.read_text(encoding='utf-8'))


def size(view):
    return len(dump(view).encode())


def check(plan, stream, sse):
    tools = read(plan / 'offer.json')
    verify(tools)
    selected = read_plan(plan, tools)
    for row in selected:
        sections = [offer(tools, enabled=True, requested=k) for k in row['groups']]
        if row['mode'] == 'full':
            sections = [tools]
            count = 0
        else:
            count = size(offer(tools, enabled=True))
        for section in sections:
            count += size([{k: obj[k] for k in ('name', 'description', 'inputSchema') if k in obj}
                           for _, obj in sorted(section.items())])
        if count != row['bytes']:
            raise ValueError('context measurement mismatch')
    for protocol, folder, reverse in [('Streamable HTTP', stream, False), ('SSE', sse, True)]:
        result = read(folder / 'trials.json')
        if (result['protocol'] != protocol or result['catalog'] != digest(tools)
                or read(folder / 'offer.json') != tools or len(result['rows']) != len(selected)):
            raise ValueError('catalog, protocol or sample size mismatch')
        for i, row in enumerate(result['rows']):
            planned = selected[i ^ int(reverse)]
            if any(row.get(k) != v for k, v in planned.items()) or row['changed']:
                raise ValueError('selection, order or route changed')
            if row['solved'] and (row['errors'] or not row['allowed'] or row['calls'] != len(row['names'])):
                raise ValueError('inconsistent outcome')
        for mode in ('full', 'search'):
            rows = [r for r in result['rows'] if r['mode'] == mode]
            totals = {k: sum(r[k] for r in rows)
                      for k in ('first', 'solved', 'calls', 'errors', 'repeats', 'searches', 'status_polls', 'bytes')}
            print(protocol, mode, len(rows), totals, 'median selection ms', median(r['selection_ms'] for r in rows),
                  'median execution ms', median([r['execution_ms'] for r in rows if 'execution_ms' in r] or [None]))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    for label in ('plan', 'stream', 'sse'):
        parser.add_argument(label, type=directory)
    args = parser.parse_args()
    check(args.plan, args.stream, args.sse)
