"""Native operation API; permission decisions remain in the 1C executor."""
import asyncio
import json

from .command_queue import channel_command_queue
from .consumer_registry import consumer_registry, current_consumer, ConsumerChanged
from .operation_journal import OperationError
from .runtime_diagnostics import add_execution_diagnostics
from .tools import validate_execute_code_params


def failure(code):
    return {'success': False, 'error': code}


async def operation_status(channel, operation_id=None, *, request_id=None):
    """Read without waiting for a consumer and without enqueueing database code."""
    try:
        store = channel_command_queue.operation_store()
        if request_id is None:
            row = store.get(channel, operation_id)
        else:
            row = store.find_by_request_id(channel, request_id)
            if row is None:
                return failure('operation_not_found')
        result = store.snapshot_row(row)
        owner = consumer_registry.consumers.get(channel)
        if row['tool'] == 'execute_code':
            enabled = (owner.diagnostics_enabled if owner and not owner.retired and owner.connection_details
                       else json.loads(row['context'] or '{}').get('diagnostics_enabled', False))
            add_execution_diagnostics(result, row, enabled)
        result['success'] = True  # status read succeeded, not necessarily execution
        return result
    except OperationError as exc:
        if request_id is not None and exc.code == 'operation_store_not_configured':
            return failure('operation_store_unavailable')
        return failure(exc.code)
    except Exception:
        return failure('operation_result_unavailable')


async def execute_operation(channel, request_id, code, execution_context='server', wait_timeout_ms=0):
    """Opt-in durable execute_code, sharing the normal 1C delivery queue."""
    try:
        if type(wait_timeout_ms) is not int or not 0 <= wait_timeout_ms <= 30000:
            return failure('invalid_wait_timeout')
        validated = validate_execute_code_params(code=code, execution_context=execution_context)
        params = {'code': validated.code, 'execution_context': validated.execution_context}
        owner = consumer_registry.consumers.get(channel)
        if owner is not None and owner.retired:
            owner = None
        token = current_consumer.set(owner)
        try:
            store = channel_command_queue.operation_store()
            existing, _ = store.find(channel, request_id, 'execute_code', params)
            if existing:
                # Repeated request does not wait for or rebind an executor.
                return await operation_status(channel, existing['id'])
            if owner is None:
                return failure('consumer_unavailable')
            if owner.mode == 'server_host' and execution_context == 'client':
                return failure('client_context_unavailable')
            if owner.mode == 'server_host':
                if 'execute_code' not in owner.tools:
                    return failure('tool_unavailable')
            context = {'execution_context': execution_context}
            if owner.diagnostics_enabled:
                context.update(diagnostics_enabled=True, connection=owner.connection_details['connection'])
            identifier = await channel_command_queue.add_operation(
                channel, request_id, 'execute_code', params,
                context=context)
            wait_timed_out = False
            if wait_timeout_ms:
                try:
                    await channel_command_queue.wait_for_result(identifier, wait_timeout_ms / 1000)
                except (asyncio.TimeoutError, KeyError):
                    wait_timed_out = True  # The operation remains accepted.
            snapshot = await operation_status(channel, identifier)
            if wait_timed_out and 'diagnostics' in snapshot:
                snapshot['diagnostics']['wait_timed_out'] = True
            return snapshot
        finally:
            current_consumer.reset(token)
    except OperationError as exc:
        return failure(exc.code)
    except ConsumerChanged:
        return failure('consumer_changed')
    except (ValueError, TypeError):
        return failure('invalid_params')
    except Exception:
        return failure('operation_store_unavailable')
