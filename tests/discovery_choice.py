"""Offline model-facing picker. Only a trial's declared tools are selectable."""
import argparse
import json
import re
import time

from catalog_discovery_runtime import TASKS, GROUPS, directory, dump, digest, offer, trials


def select(root, trial, action, selection):
    task, mode = {i: (t, m) for i, t, m in trials()}[trial]
    catalog = json.loads((root / 'offer.json').read_text(encoding='utf-8'))
    path = root / f'final-{trial}.json'
    now = time.perf_counter_ns()
    if path.exists():
        state = json.loads(path.read_text(encoding='utf-8'))
        if 'names' in state or action == 'open' or state['digest'] != digest(catalog):
            raise ValueError('completed trial, duplicate start or changed catalog')
    elif action != 'open':
        raise ValueError('open this trial first')
    else:
        state = dict(task=task, mode=mode, opened=now, digest=digest(catalog),
                     groups=[], bytes=0, exposed=[])
    if 'rest' in state and action != 'more':
        raise ValueError('finish reading this offer first')
    if action == 'more':
        text = state.pop('rest')
    elif action == 'submit':
        if not selection or len(selection) > 12 or any(not re.fullmatch('[a-z0-9_]+', n) for n in selection):
            raise ValueError('supply tool names only')
        state.update(names=selection, selection_ms=round((now-state['opened'])/1e6))
        print('Recorded')
    else:
        key = None if action == 'open' else action
        if key:
            if mode != 'search' or key not in GROUPS:
                raise ValueError('group unavailable')
            state['groups'].append(key)
        else:
            print(TASKS[task][0])
        shown = offer(catalog, enabled=mode == 'search', requested=key)
        menu = shown is GROUPS
        if not menu:
            state['exposed'] += sorted(shown)
        # One identical representation in both arms. Include full descriptions
        # and input schemas, exclude output schemas from the model prompt.
        view = shown if menu else [{k: tool[k] for k in ('name', 'description', 'inputSchema') if k in tool}
                                  for _, tool in sorted(shown.items())]
        text = dump(view)
        state['bytes'] += len(text.encode())
    if action != 'submit':
        # Page the same payload in both arms for clients with an output cap.
        print(text[:18000])
        if len(text) > 18000:
            state['rest'] = text[18000:]
            print('MORE')
        else:
            print('END OF OFFER')
    path.write_text(dump(state), encoding='utf-8')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('stand')
    parser.add_argument('trial', choices=[i for i, _, _ in trials()])
    parser.add_argument('action', choices=['open', *GROUPS, 'more', 'submit'])
    parser.add_argument('names', nargs='*')
    args = parser.parse_args()
    select(directory(args.stand), args.trial, args.action, args.names)
