"""Read-only MCP tools backed by this proxy's journal and channel observations."""
import time

from mcp.types import Tool

from . import __version__
from .command_queue import channel_command_queue
from .consumer_registry import LEASE_SECONDS, consumer_registry
from .operation_api import failure, operation_status


LOOKUP = 'get_operation_by_request_id'
DIAGNOSTICS = {
    'get_channel_status': 'Контакт с 1С и очередь выбранного канала Python-прокси. Без обращения к 1С.',
    'list_channels': 'Проверить регистрацию выбранного канала Python-прокси. Другие каналы не перечисляются.',
}


def _diagnostic_schema(name):
    objects = {'type': 'array', 'items': {'type': 'object'}}
    props = {
        'success': {'type': 'boolean', 'const': True}, 'version': {'type': 'integer'},
        'proxy_version': {'type': 'string'}, 'proxy_capabilities': {'type': 'array', 'items': {'type': 'string'}},
    }
    if name == 'list_channels':
        props.update(channel_count={'type': 'integer', 'minimum': 0}, ungrouped=objects,
                     groups={'type': 'array', 'items': {
                         'type': 'object', 'required': ['database_id', 'channels'],
                         'properties': {'database_id': {'type': 'string'}, 'channels': objects}}})
    else:
        props.update(channel={'type': 'string'}, transport={'enum': ['file', 'http']},
                     instances=objects, session_count={'type': ['integer', 'null']},
                     presence={'type': 'object'}, warnings={'type': 'array', 'items': {'type': 'string'}})
    success = {'type': 'object', 'required': list(props), 'properties': props}
    error = {'type': 'object', 'required': ['success', 'error'],
             'properties': {'success': {'const': False}, 'error': {'type': 'string'}}}
    return {'type': 'object', 'required': ['result'], 'properties': {'result': {'oneOf': [success, error]}}}


def local_tools(catalog):
    """These adapters never become executor commands or generated form handlers."""
    key = catalog['execute_code_operation'].inputSchema['properties']['request_id']
    yield Tool(name=LOOKUP, description='Read an existing operation by its original request_id without dispatching a command',
               inputSchema={'type': 'object', 'properties': {'request_id': key},
                            'required': ['request_id'], 'additionalProperties': False},
               outputSchema=catalog['get_operation'].outputSchema)
    for name, description in DIAGNOSTICS.items():
        yield Tool(name=name, description=description, outputSchema=_diagnostic_schema(name),
                   inputSchema={'type': 'object', 'properties': {}, 'additionalProperties': False})


async def read_local(name, channel, arguments):
    if not isinstance(arguments, dict):
        return failure('invalid_params')
    if name == LOOKUP:
        key = arguments.get('request_id')
        if not isinstance(key, str) or not 1 <= len(key) <= 128:
            return failure('invalid_request_id')
        if len(arguments) != 1:
            return failure('invalid_params')
        return await operation_status(channel, request_id=key)
    if arguments:
        return failure('invalid_params')
    if name not in DIAGNOSTICS:
        return failure('tool_unavailable')

    # A Python channel is not bound to a database ID or a distinct form
    # instance. A file bridge alone proves neither presence nor readiness.
    now = time.monotonic()
    owner = consumer_registry.consumers.get(channel)
    status = consumer_registry.connection_status(channel, now)
    age = status['last_seen_seconds_ago']
    file = owner is not None and owner.mode == 'file'
    registered = owner is not None and not owner.retired and (file or age is not None)
    state = 'unknown' if age is None else ('fresh' if registered and age < LEASE_SECONDS else 'stale')
    warnings = ['compatibility_unknown']
    if state != 'fresh':
        warnings.append('presence_' + state)
    summary = {
        'transport': 'file' if file else 'http', 'dynamic': False,
        'registration': ('configured' if file else 'legacy') if registered else 'unregistered',
        'presence': {'state': state, 'age_seconds': age, 'ttl_seconds': LEASE_SECONDS},
        'session_count': None, 'warnings': warnings,
    }
    common = {'success': True, 'version': 1, 'proxy_version': __version__, 'proxy_capabilities': list(DIAGNOSTICS)}
    if name == 'list_channels':
        rows = [{'name': channel, **summary}] if registered else []
        return {**common, 'channel_count': len(rows), 'groups': [], 'ungrouped': rows}
    # Do not expose connection details, the lease, operation IDs or payloads.
    return {**common, 'channel': channel, **summary, 'instances': [],
            'readiness': status['readiness'], 'last_seen_at': status['last_seen_at'],
            'last_seen_seconds_ago': age, **channel_command_queue.channel_status(channel, now)}
