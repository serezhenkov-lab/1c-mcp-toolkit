"""Versioned 1C consumer binding. State is confined to the asyncio event loop."""
import asyncio
from contextvars import ContextVar
from dataclasses import dataclass, field
from datetime import datetime, timezone
import time
import uuid

HOST_TOOLS = frozenset({'execute_query', 'execute_code', 'get_metadata', 'get_event_log',
                       'get_object_by_link', 'get_link_of_object',
                       'find_references_to_object', 'get_access_rights', 'get_bsl_syntax_help'})
LEASE_SECONDS = 60.0


class ConsumerChanged(RuntimeError):
    pass


@dataclass(eq=False)
class Consumer:
    channel: str
    mode: str
    identity: tuple = ()
    tools: frozenset = HOST_TOOLS
    lease: str = field(default_factory=lambda: uuid.uuid4().hex)
    generation: str = field(default_factory=lambda: uuid.uuid4().hex.upper())
    seen: float = field(default_factory=time.monotonic)
    retired: bool = False
    last_seen_monotonic: float | None = None
    last_seen_at: datetime | None = None
    connection_details: dict | None = None
    connection_observed_at: float | None = None
    diagnostic_reads: frozenset = frozenset()
    diagnostic_until: float = 0

    def has_diagnostic(self, name):
        return (not self.retired and time.monotonic() < self.diagnostic_until
                and name in self.diagnostic_reads)

    def observe_diagnostics(self, reports, ttl):
        supported = None
        for report in reports:
            caps = report.get('capabilities')
            if (type(report.get('version')) is not int or report['version'] != 1
                    or not isinstance(caps, list) or len(caps) > 32):
                supported = set()
                break
            names = {v[5:] for v in caps if isinstance(v, str) and v.startswith('diag_')}
            supported = names if supported is None else supported & names
        self.diagnostic_reads = frozenset(supported or ())
        self.diagnostic_until = time.monotonic() + ttl

    @property
    def diagnostics_enabled(self):
        return bool(self.connection_details and self.connection_details['enabled'])


current_consumer: ContextVar[Consumer | None] = ContextVar('current_consumer', default=None)


class ConsumerRegistry:
    def __init__(self):
        self.consumers = {}
        self.waiters = {}

    def check(self, consumer):
        if consumer is not None and (consumer.retired or self.consumers.get(consumer.channel) is not consumer):
            raise ConsumerChanged('1C channel owner changed; request was not repeated')

    def record_activity(self, consumer):
        """Record an accepted external 1C request without changing its lease."""
        if consumer is None or consumer.retired or self.consumers.get(consumer.channel) is not consumer:
            return
        consumer.last_seen_monotonic = time.monotonic()
        consumer.last_seen_at = datetime.now(timezone.utc)

    def activity_status(self, channel, now):
        """Read one channel, including its last contact before explicit release."""
        consumer = self.consumers.get(channel)
        if consumer is None or consumer.last_seen_monotonic is None:
            return {'last_seen_at': None, 'last_seen_seconds_ago': None}
        return {
            'last_seen_at': consumer.last_seen_at.isoformat(timespec='milliseconds').replace('+00:00', 'Z'),
            'last_seen_seconds_ago': round(max(0, now - consumer.last_seen_monotonic), 3),
        }

    def connection_status(self, channel, now):
        consumer = self.consumers.get(channel)
        activity = self.activity_status(channel, now)
        age = activity['last_seen_seconds_ago']
        details = None
        if consumer is None or age is None:
            readiness = 'unknown'
        elif consumer.retired or age >= LEASE_SECONDS:
            readiness = 'disconnected'
        elif (consumer.connection_observed_at is not None
              and now - consumer.connection_observed_at < LEASE_SECONDS):
            readiness = 'ready'
            if consumer.diagnostics_enabled:
                details = consumer.connection_details['connection']
        else:
            readiness = 'unknown'
        return {
            **activity,
            'readiness': readiness,
            'connection': details,
        }

    def retire(self, consumer):
        if consumer is None:
            return
        consumer.retired = True
        from .command_queue import channel_command_queue
        channel_command_queue.invalidate_consumer(consumer)

    def bind(self, channel, mode, identity=(), tools=HOST_TOOLS):
        old = self.consumers.get(channel)
        if old and not old.retired:
            if old.mode == mode and old.identity == identity:
                if old.tools != tools:
                    raise ConsumerChanged('Capabilities changed without a new owner')
                old.seen = time.monotonic()
                return old
            # A configured file channel is reserved until its runtime stops,
            # including periods without commands or an attached RDP client.
            if old.mode == 'file':
                raise ConsumerChanged('Channel reserved for file transport')
            from .command_queue import channel_command_queue
            queue = channel_command_queue._channels.get(channel)
            now = time.monotonic()
            # A sequential BSL command can occupy its controller longer than a
            # heartbeat interval. Silence during a live command is not vacancy.
            busy = queue is not None and any(
                command.consumer is old and not command.result_event.is_set()
                and (command.durable or command.deadline is not None and command.deadline > now)
                for command in queue._pending.values()
            )
            if now - old.seen < LEASE_SECONDS or busy:
                raise ConsumerChanged('Channel already has an active 1C consumer')
        self.retire(old)
        value = Consumer(channel, mode, identity, frozenset(tools))
        self.consumers[channel] = value
        for event in self.waiters.get(channel, ()):
            event.set()
        return value

    def require(self, channel, lease):
        value = self.consumers.get(channel)
        if value is None or value.retired or value.mode != 'server_host' or value.lease != lease:
            raise ConsumerChanged('Server host registration required')
        value.seen = time.monotonic()
        return value

    async def wait(self, channel):
        while True:
            value = self.consumers.get(channel)
            if value is not None and not value.retired:
                return value
            event = asyncio.Event()
            waiters = self.waiters.setdefault(channel, set())
            waiters.add(event)
            try:
                await event.wait()
            finally:
                waiters.discard(event)
                if not waiters and self.waiters.get(channel) is waiters:
                    self.waiters.pop(channel, None)


consumer_registry = ConsumerRegistry()


def check_current():
    consumer_registry.check(current_consumer.get())
