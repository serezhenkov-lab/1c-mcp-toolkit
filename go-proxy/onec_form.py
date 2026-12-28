"""Bound Toolkit MCP client for the Accounting value-list fixture, TASK-114.

Caller supplies an authenticated channel and checks the agent launch, test
identity and DVC generation. No arbitrary BSL, field values or target names
are accepted by the action API. Never retry an uncertain mutation.
"""
import asyncio
from dataclasses import dataclass
from uuid import UUID, uuid4

_FORM = "ОбщаяФорма.ВводЗначенийСпискомСФлажками"
_PARAMS = """
Ключ114 = "Toolkit-@key";
Строки114 = Новый СписокЗначений;
Строки114.Добавить("Тест 1");
Строки114.Добавить("Тест 2");
Парам114 = Новый Структура;
Парам114.Вставить("ОписаниеТипов", Новый ОписаниеТипов("Строка"));
Парам114.Вставить("ЗначенияДляВыбораЗаполнены", Истина);
Парам114.Вставить("ОграничиватьВыборУказаннымиЗначениями", Ложь);
Парам114.Вставить("БыстрыйВыбор", Ложь);
Парам114.Вставить("ЗначенияДляВыбора", Строки114);
Парам114.Вставить("Отмеченные", Новый СписокЗначений);
Парам114.Вставить("Представление", Ключ114);
Парам114.Вставить("ВыборГруппИЭлементов", Неопределено);
Парам114.Вставить("ПараметрыВыбора", Новый Массив);
Парам114.Вставить("КлючУникальности", Ключ114);
"""
_TARGET = _PARAMS + f"""
Форма114 = ПолучитьФорму("{_FORM}", Парам114, ЭтаФорма, Ключ114);
"""
_OPEN = _TARGET + """
Если Форма114.Открыта() Тогда
    Результат = "exists";
Иначе
    Форма114.РежимОткрытияОкна = РежимОткрытияОкнаФормы.Независимый;
    Форма114.Открыть();
    Результат = "opened";
КонецЕсли;
"""
_ROW = _TARGET + """
Результат = "refused";
Если Не Форма114.Открыта() Тогда
    Результат = "closed";
ИначеЕсли Форма114.ВладелецФормы = ЭтаФорма
    И Форма114.Заголовок = Ключ114 И Форма114.Список.Количество() = 2 Тогда
    Таблица114 = Форма114.Элементы.Список;
    Пометка114 = Форма114.Элементы.СписокПометка;
    Значение114 = Форма114.Элементы.СписокЗначение;
    Первая114 = Форма114.Список[0];
    Вторая114 = Форма114.Список[1];
    Если Таблица114.Видимость И Таблица114.Доступность И Не Таблица114.ТолькоПросмотр
        И Пометка114.Видимость И Пометка114.Доступность И Не Пометка114.ТолькоПросмотр
        И Значение114.Видимость И Значение114.Доступность И Не Значение114.ТолькоПросмотр
        И Первая114.Значение = "Тест 1" И Не Первая114.Пометка
        И (Вторая114.Значение = "Тест 2" Или Вторая114.Значение = "@sample") Тогда
"""
_GUARD = _ROW.replace("@sample", "Проверено 114") + """
        Состояние114 = ?(Таблица114.ТекущаяСтрока = Вторая114.ПолучитьИдентификатор(), "1", "0")
            + ?(Вторая114.Пометка, "1", "0") + ?(Вторая114.Значение = "Проверено 114", "1", "0");
        Если Значение114.ТекстРедактирования <> "" Тогда
            Если Таблица114.ТекущийЭлемент = Значение114
                И Значение114.ТекстРедактирования = Вторая114.Значение Тогда
                Состояние114 = "edit-" + Состояние114;
            Иначе
                Состояние114 = "unexpected";
            КонецЕсли;
        КонецЕсли;
        @action
    КонецЕсли;
КонецЕсли;
"""
# The field receives the standard choice event. Only the form's own handler
# may set the check mark on this path. The temporary chooser is never opened.
_CHOICE = f"""КлючВыбора114 = Ключ114 + "-pick";
            Парам114.КлючУникальности = КлючВыбора114;
            Парам114.Представление = КлючВыбора114;
            Подбор114 = ПолучитьФорму("{_FORM}", Парам114, Значение114, КлючВыбора114);
            Если Не Подбор114.Открыта() И Подбор114.ВладелецФормы = Значение114 Тогда
                Подбор114.ОповеститьОВыборе("Проверено 114");
            КонецЕсли;"""
_END_EDIT = "Таблица114.ЗакончитьРедактированиеСтроки(Ложь);"
_STEPS = {
    "select": ("000", "Таблица114.ТекущаяСтрока = Вторая114.ПолучитьИдентификатор();", "100"),
    "check": ("100", "Вторая114.Пометка = Истина;", "110"),
    "fill": ("110", 'Вторая114.Значение = "Проверено 114";', "111"),
    "begin_edit": ("100", """Форма114.ТекущийЭлемент = Таблица114;
            Таблица114.ТекущийЭлемент = Значение114;
            Таблица114.ИзменитьСтроку();""", "edit-100"),
    "end_unchanged": ("edit-100", _END_EDIT, "100"),
    "choose": ("edit-100", _CHOICE, "edit-101"),
    "end_edit": ("edit-101", _END_EDIT, "111"),
    "close": ("111", "Форма114.Закрыть();", "closed"),
}


class FormError(RuntimeError):
    """No retry implied. Inspect the operation and the form separately."""


def _command(key, action):
    if type(key) is not UUID or key.version != 4:
        raise ValueError("invalid run")
    if action == "open":
        source = _OPEN
    elif action == "inspect":
        source = _GUARD.replace("@action", "Результат = Состояние114;")
    else:
        expected, operation, _ = _STEPS[action]
        source = _GUARD.replace("@action", f"""Если Состояние114 = "{expected}" Тогда
            {operation}
            Результат = "applied";
        КонецЕсли;""")
    return source.replace("@key", key.hex)


@dataclass(frozen=True)
class AgentLaunch:
    """A previously verified ensure_toolkit launch on an isolated test base."""

    session: str
    request_id: str
    pid: int

    async def verify(self, agent_call, same_route):
        if not (self.session and self.request_id and type(self.pid) is int and self.pid > 0
                and same_route() is True):
            raise FormError("missing launch binding")
        status = await agent_call("rdp_status", {})
        matches = [s for s in status.get("sessions", []) if s.get("session") == self.session]
        if not (status.get("success") and len(matches) == 1 and matches[0].get("state") == "online"
                and "rdp_ensure_toolkit" in matches[0].get("tools", [])):
            raise FormError("agent unavailable")
        task = await agent_call("rdp_task_status", {
            "session": self.session, "request_id": self.request_id, "wait_ms": 1800,
        })
        process = (task.get("execution") or {}).get("process") or {}
        if not (task.get("success") and task.get("request_id") == self.request_id
                and task.get("action") == "ensure_toolkit" and task.get("state") == "running"
                and task.get("toolkit") == "ready" and process.get("pid") == self.pid
                and same_route() is True):
            raise FormError("launch changed")
        # The readiness probe can hold the channel until its acknowledgement.
        await asyncio.sleep(0.7)
        return same_route() is True


class ValueListForm:
    """Only use with an authenticated MCP client and a fail-closed launch check."""
    def __init__(self, call, verify_launch, *, channel, database_id, registered_at, key=None):
        if not all((channel, database_id, registered_at)):
            raise ValueError("missing binding")
        self._binding = channel, database_id, registered_at
        self._call = call
        self._verify = verify_launch
        self._key = uuid4() if key is None else key
        self.last_request = None
        self.last_mutation = None

    @property
    def key(self):
        return self._key

    async def _check(self):
        if await self._verify() is not True:
            raise FormError("unverified launch")
        await self._channel()

    async def _channel(self):
        status = await self._call("get_channel_status", {})
        instances = status.get("instances") or []
        if not (status.get("success") and status.get("transport") == "rdp_dvc"
                and status.get("link") == "online" and status.get("can_dispatch")
                and status.get("transport_contact", {}).get("state") == "fresh"
                and status.get("session_count") == len(instances) == 1
                and instances[0].get("fresh")
                and (status.get("channel"), status.get("database_id"),
                     instances[0].get("registered_at")) == self._binding):
            raise FormError("session changed")

    async def _send(self, action):
        code = _command(self.key, action)
        await self._check()
        return await self._execute(code, action)

    async def _execute(self, code, action):
        self.last_request = "form114-" + uuid4().hex
        if action != "inspect":
            self.last_mutation = self.last_request
        reply = await self._call("execute_code_operation", {
            "execution_context": "client", "code": code, "request_id": self.last_request,
            "wait_timeout_ms": 6000,
        })
        result = reply.get("result") or {}
        if not (reply.get("success") and reply.get("status") == "succeeded"
                and reply.get("result_available") and result.get("success")):
            raise FormError("unconfirmed " + self.last_request)
        return result.get("data")

    async def inspect(self):
        state = await self._send("inspect")
        if state not in ("000", "100", "110", "111", "edit-100", "edit-101", "closed"):
            raise FormError("unexpected form")
        return state

    async def apply(self, action):
        if action != "open" and action not in _STEPS:
            raise ValueError("unsupported action")
        expected = "000" if action == "open" else _STEPS[action][2]
        answer = await self._send(action)
        if answer != ("opened" if action == "open" else "applied"):
            raise FormError("precondition failed")
        await asyncio.sleep(0.4)
        if await self.inspect() != expected:
            raise FormError("effect unconfirmed")
        return expected


class KeyboardForm(ValueListForm):
    """A single bounded Dev experiment. No caller-supplied text or target."""

    _caption = "Бухгалтерия предприятия, редакция 3.0"

    def _marker(self):
        try:
            uid = UUID(self.batch_id)
        except (TypeError, AttributeError, ValueError) as exc:
            raise FormError("missing batch binding") from exc
        if uid.version != 7 or str(uid) != self.batch_id:
            raise FormError("invalid batch binding")
        return "Toolkit114-" + str(uid) + "-"

    def __init__(self, call, agent_call, launch, same_route, *, channel, database_id,
                 registered_at, key=None):
        self.launch = launch
        self.agent_call = agent_call
        self.same_route = same_route
        self.batch_id = None
        super().__init__(call, lambda: launch.verify(agent_call, same_route),
                         channel=channel, database_id=database_id,
                         registered_at=registered_at, key=key)

    async def _editor(self, action):
        if not self.batch_id or type(self.key) is not UUID or self.key.version != 4:
            raise FormError("missing editor binding")
        marker = self._marker()
        # Do not return the application caption or the contents of a field.
        source = _ROW.replace("@sample", "114")
        condition = """Таблица114.ТекущаяСтрока = Вторая114.ПолучитьИдентификатор()
            И Таблица114.ТекущийЭлемент = Значение114"""
        step = {
            "arm": f"""Если {condition} И Не Вторая114.Пометка
                И ПолучитьЗаголовокКлиентскогоПриложения() = "{self._caption}"
                И Вторая114.Значение = "Тест 2" И Значение114.ТекстРедактирования = "Тест 2" Тогда
                УстановитьЗаголовокКлиентскогоПриложения("{marker}0");
                Результат = "armed";
            КонецЕсли;""",
            "ack": f"""Если {condition} И Не Вторая114.Пометка
                И ПолучитьЗаголовокКлиентскогоПриложения() = "{marker}0"
                И Значение114.ТекстРедактирования = "114" Тогда
                УстановитьЗаголовокКлиентскогоПриложения("{marker}3");
                Результат = "matched";
            КонецЕсли;""",
            "finish": f"""Если {condition} И Не Вторая114.Пометка
                И ПолучитьЗаголовокКлиентскогоПриложения() = "{marker}3" Тогда
                Таблица114.ЗакончитьРедактированиеСтроки(Ложь);
                Результат = "finished";
            КонецЕсли;""",
            "effect": f"""Если {condition} И Вторая114.Пометка И Вторая114.Значение = "114"
                И Значение114.ТекстРедактирования = "" Тогда
                Результат = "marked";
            КонецЕсли;""",
            "close": """Если Вторая114.Пометка И Вторая114.Значение = "114"
                И Значение114.ТекстРедактирования = "" Тогда
                Форма114.Закрыть();
                Результат = "closed";
            КонецЕсли;""",
        }[action]
        # The agent serializes calls on its own link while waiting for the
        # receipt. Only use the independently authenticated 1C link for it.
        if action == "ack":
            if self.same_route() is not True:
                raise FormError("channel changed during batch")
            await self._channel()
        else:
            await self._check()
        return await self._execute(source.replace("@key", self.key.hex) + step +
                                   "\nКонецЕсли;\nКонецЕсли;", action)

    async def reset_caption(self):
        if not self.batch_id:
            return
        await self._check()
        marker = self._marker()
        answer = await self._execute(f"""Текущий114 = ПолучитьЗаголовокКлиентскогоПриложения();
Если Текущий114 = "{marker}0" Или Текущий114 = "{marker}3" Тогда
    УстановитьЗаголовокКлиентскогоПриложения("{self._caption}");
КонецЕсли;
Результат = ?(ПолучитьЗаголовокКлиентскогоПриложения() = "{self._caption}", "reset", "changed");""", "reset")
        if answer != "reset":
            raise FormError("caption changed")

    async def type_sample(self, request_id):
        uid = UUID(request_id)
        if uid.version != 7 or str(uid) != request_id or self.batch_id is not None:
            raise FormError("invalid or repeated keyboard request")
        self.batch_id = request_id
        try:
            if await self._editor("arm") != "armed":
                raise FormError("editor unavailable")
            await asyncio.sleep(.45)
            await self._check()
            pending = asyncio.create_task(self.agent_call("rdp_type_test_digits", {
                "session": self.launch.session, "launch_id": self.launch.request_id,
                "request_id": request_id, "target": "onec_fixture.second_value",
                "expected": "digits_confirmed",
            }))
            matched = False
            try:
                await asyncio.sleep(1.5)
                if not pending.done():
                    matched = await self._editor("ack") == "matched"
            finally:
                result = await pending
            if not (matched and result.get("success") and result.get("verified")
                    and result.get("state") == "succeeded" and result.get("request_id") == request_id
                    and result.get("action") == "type_test_digits"):
                raise FormError("keyboard effect unconfirmed")
            if await self._editor("finish") != "finished" or await self._editor("effect") != "marked":
                raise FormError("row handler unconfirmed")
            return "marked"
        finally:
            await self.reset_caption()

    async def close_sample(self):
        if await self._editor("close") != "closed" or await self.inspect() != "closed":
            raise FormError("fixture still open")
