"""Shared Toolkit catalog. The generation scripts only need the standard library."""
import json
from pathlib import Path


def _unique_fields(pairs):
    fields = {}
    for key, value in pairs:
        if key in fields:
            raise ValueError(f'Duplicate JSON key in tool catalog: {key}')
        fields[key] = value
    return fields


def read_catalog(path=Path(__file__).with_name('catalog.json')):
    entries = json.loads(Path(path).read_text(encoding='utf-8'), object_pairs_hook=_unique_fields)
    if not isinstance(entries, list):
        raise ValueError('Expected a list of tool definitions')
    names = set()
    for entry in entries:
        name = entry['name']
        if name in names:
            raise ValueError(f'Duplicate tool in catalog: {name}')
        names.add(name)
    return entries


def public_schema(entry):
    """Keep the three-field contract of the legacy Python schema exports."""
    return {key: entry[key] for key in ('name', 'description', 'inputSchema')}


def schema_for(name):
    for entry in read_catalog():
        if entry['name'] == name:
            return public_schema(entry)
    raise KeyError(name)
