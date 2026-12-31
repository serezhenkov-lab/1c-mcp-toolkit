"""Последовательный файловый канал к клиенту 1С через перенаправленный диск RDP."""

import asyncio
import json
import logging
import os
import re
import time
from datetime import timedelta
from pathlib import Path
from uuid import uuid4

import anyio

from .consumer_registry import consumer_registry

logger = logging.getLogger(__name__)


def configured_channels(environ=None):
    """Единый CSV-список для одного или нескольких файловых каналов."""
    env = os.environ if environ is None else environ
    if not env.get('FILE_BRIDGE_ROOT'):
        return []
    raw = env.get('FILE_BRIDGE_CHANNELS', '')
    if not raw.strip():
        raise ValueError('Set FILE_BRIDGE_CHANNELS, for example: 1703784,1690771')
    channels = [part.strip() for part in raw.split(',')]
    reserved = {'CON', 'PRN', 'AUX', 'NUL', 'CLOCK$'}
    reserved.update(f'{prefix}{number}' for prefix in ('COM', 'LPT') for number in range(1, 10))
    seen = set()
    for channel in channels:
        if not re.fullmatch(r'[a-zA-Z0-9_-]{1,64}', channel) or channel.upper() in reserved:
            raise ValueError(f'Invalid file bridge channel: {channel!r}')
        if channel.lower() in seen:
            raise ValueError(f'Duplicate file bridge channel: {channel!r}')
        seen.add(channel.lower())
    return channels


def write_json(path: Path, value: dict) -> None:
    """Публикация только полностью записанного документа в том же каталоге."""
    temporary = path.with_suffix('.tmp')
    with temporary.open('w', encoding='utf-8') as stream:
        json.dump(value, stream, ensure_ascii=False)
        stream.flush()
        os.fsync(stream.fileno())
    temporary.replace(path)


class FileTransport:
    def __init__(self, root, channel, queue, timeout, result_model):
        self.channel = channel
        self.queue = queue
        self.timeout = timeout
        self.result_model = result_model
        self.directory = Path(root).resolve() / str(uuid4())
        self.directory.mkdir(parents=True)
        self.active = None
        self.active_tool = None
        self.control = None
        self.restart_sent = False
        write_json(self.directory / 'session.json', {'version': 1, 'channel': channel})
        # Публикуется после готовности сеанса; путь в 1С остаётся постоянным.
        write_json(self.directory.parent / 'current.json', {
            'version': 1, 'channel': channel, 'session': self.directory.name,
        })
        self._probe = str(uuid4())
        self._signals = {}
        self._next_scan = 0
        self._presence = self.directory.parent / 'presence'
        try:
            self._presence.mkdir(exist_ok=True)
            if not self._presence.is_symlink() and self._presence.resolve().parent == self.directory.parent:
                write_json(self._presence / 'probe.json', dict(version=1, channel=channel,
                                                             session=self.directory.name, id=self._probe))
        except OSError:
            logger.warning('Form discovery unavailable for %s', channel)
        logger.info('RDP file channel: %s (channel=%s)', self.directory.parent, channel)
        logger.info('RDP file session: %s (channel=%s)', self.directory, channel)

    async def _collect(self, identifier):
        if identifier is not None:
            event_path = self.directory / (identifier + '.lifecycle.json')
            if event_path.exists():
                if event_path.stat().st_size > 4096:
                    raise ValueError('Lifecycle event exceeds 4 KiB')
                event = self.result_model(**json.loads(event_path.read_text(encoding='utf-8-sig')))
                if event.id != identifier or event.lifecycle_event is None:
                    raise ValueError('Invalid lifecycle file event')
                await self.queue.observe_operation(self.channel, event.id, event.lifecycle_event, event.lifecycle_seq, event.progress)
                # The writer may replace the file while we read it. Keep the latest
                # event until final delivery; idempotent observation avoids an unlink race.
            response = self.directory / (identifier + '.response.json')
            if not response.exists():
                # Не повторяем команду и не запускаем следующую при неизвестном исходе.
                return False
            if response.stat().st_size > 32 * 1024 * 1024:
                raise ValueError('File response exceeds 32 MiB')
            body = json.loads(response.read_text(encoding='utf-8-sig'))
            result = self.result_model(**body)
            if result.id != identifier:
                raise ValueError('File response id mismatch')
            payload = result.model_dump(exclude={'id'}, exclude_none=True)
            if 'base' in result.model_fields_set:
                payload['base'] = result.base
            await self.queue.set_result(identifier, payload)
            for suffix in ('.response.json', '.running', '.request.json', '.lifecycle.json', '.fence.json'):
                (self.directory / (identifier + suffix)).unlink(missing_ok=True)
            return True
        return False

    def _observe_forms(self):
        # A redirected drive may retain files across restarts. Only a new sequence
        # in our session renews freshness, measured on the proxy clock.
        owner = consumer_registry.consumers.get(self.channel)
        now = time.monotonic()
        if not owner or owner.mode != 'file' or now < self._next_scan:
            return
        self._next_scan = now + 2
        reports = []
        try:
            if self._presence.resolve().parent != self.directory.parent:
                return
            for path in self._presence.glob('*.json'):
                if not re.fullmatch('[a-f0-9-]{36}', path.stem) or path.is_symlink():
                    continue
                try:
                    with path.open('rb') as stream:
                        raw = stream.read(4097)
                    if len(raw) > 4096:
                        continue
                    row = json.loads(raw)
                except (ValueError, RecursionError, OSError):
                    continue
                if (not isinstance(row, dict) or row.get('channel') != self.channel
                        or row.get('session') != self.directory.name or row.get('instance') != path.stem
                        or row.get('probe') != self._probe or type(row.get('seq')) is not int):
                    continue
                seq, seen = self._signals.get(path.stem, (0, 0))
                if row['seq'] > seq:
                    if len(self._signals) >= 128 and path.stem not in self._signals:
                        owner.observe_diagnostics([], 0)
                        return
                    self._signals[path.stem] = row['seq'], now
                    seen = now
                if now - seen < 18:
                    reports.append(row)
        except OSError:
            reports.clear()
        owner.observe_diagnostics(reports, 2.5)

    async def step(self):
        self._observe_forms()
        if await self._collect(self.active):
            self.active = None
            self.active_tool = None
        if await self._collect(self.control):
            self.control = None
        if self.control is not None:
            return
        if self.active is not None:
            # Only an already claimed request can be interrupted. Keep its files
            # and identity until its own response arrives; never republish it.
            if (self.restart_sent or self.active_tool in ('restart_1c_session', 'close_1c_session')
                    or not (self.directory / (self.active + '.running')).exists()):
                return
            command = await self.queue.get_next_command(
                self.channel, timeout=0, allowed_tools={'restart_1c_session'})
            if command is not None:
                # Set before IO: an ambiguous publication failure must not retry.
                self.control = command.id
                self.restart_sent = True
                self._publish(command)
            return

        command = await self.queue.get_next_command(self.channel, timeout=0)
        if command is None:
            return
        # Устанавливается до записи: неоднозначную ошибку публикации нельзя повторять.
        self.active = command.id
        self.active_tool = command.tool
        self.restart_sent = False
        self._publish(command)

    def _publish(self, command):
        body = command.to_dict()
        body['channel'] = self.channel
        body['expires_at'] = (command.created_at + timedelta(seconds=self.timeout)).strftime('%Y%m%d%H%M%S')
        write_json(self.directory / (command.id + '.request.json'), body)

    async def revoke_session(self):
        """Дождаться завершения краткого чтения session.json клиентом Windows/RDP."""
        with anyio.CancelScope(shield=True):
            for attempt in range(50):
                try:
                    (self.directory / 'session.json').unlink(missing_ok=True)
                    return
                except OSError as exc:
                    # Только sharing/lock violation: ошибки прав не скрываем.
                    if getattr(exc, 'winerror', None) not in (32, 33) or attempt == 49:
                        raise
                    await asyncio.sleep(0.1)

    async def run(self):
        try:
            while True:
                await self.step()
                await asyncio.sleep(0.25)
        except Exception:
            logger.exception('File transport for channel %s stopped; restart with a fresh session directory',
                             self.channel)
        finally:
            # Старые задания не должны исполняться после штатной остановки прокси.
            await self.revoke_session()
