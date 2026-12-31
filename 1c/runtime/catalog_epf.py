"""Регистрация инструментов EPF. Серверный исполнитель и DVC имеют свой допуск."""
import json
from pathlib import Path
import re


RUNTIME = Path(__file__).resolve().parent


def _replace(text, label, body, indent=''):
    start = f'\n{indent}// BEGIN GENERATED {label}\n'
    stop = f'\n{indent}// END GENERATED {label}\n'
    if text.count(start) != 1 or text.count(stop) != 1:
        raise ValueError(f'Повреждены границы {label}')
    left, right = text.index(start) + len(start), text.index(stop) + 1
    if right < left or '// BEGIN GENERATED ' in text[left:right] or '// END GENERATED ' in text[left:right]:
        raise ValueError(f'Пересекаются границы {label}')
    return text[:left] + (body + '\n' if body else '') + text[right:]


def _literal(value):
    if isinstance(value, str):
        if any(ord(c) < 32 for c in value):
            raise ValueError('Управляющие символы в строковом значении по умолчанию')
        return '"' + value.replace('"', '""') + '"'
    if type(value) is bool:
        return 'Истина' if value else 'Ложь'
    if type(value) is int:
        return str(value)
    raw = json.dumps(value, ensure_ascii=False, separators=(',', ':'), allow_nan=False)
    return 'ПрочитатьJSON2("' + raw.replace('"', '""') + '")'


def _base_registration(text, tool, server):
    """Сохраняем описания полей и ограничения составных параметров 1С."""
    name = tool['name']
    suffix = ''.join(s[:1].upper() + s[1:] for s in name.split('_'))
    method = 'Схема' + suffix
    source = text.partition(f'Функция {method}()\n')[2].partition('\nКонецФункции')[0]
    fields = re.findall(r'^\s*Свойства\.Вставить\("(\w+)"', source, re.M)
    schema = tool['inputSchema']
    if (not source or f'Функция ОписаниеTool{suffix}()' not in text
            or sorted(fields) != sorted(schema['properties'])):
        raise ValueError(f'Состав параметров EPF не совпадает с контрактом {name}')
    required = set(re.findall(r'Требуемые\.Добавить\("(\w+)"\)', source))
    if required != set(schema.get('required', [])):
        raise ValueError(f'Обязательные параметры EPF не совпадают с контрактом {name}')
    yield f'\tИмяИнструмента = "{name}";'
    if server:
        yield '\tЕсли СерверныеИнструменты.Найти(ИмяИнструмента) <> Неопределено'
        yield '\t\tИ ПроверитьДоступностьИнструментаMCP(КонтекстРантайма, ИмяИнструмента) = Неопределено Тогда'
    else:
        yield '\tЕсли ПроверитьДоступностьИнструментаMCP(ИмяИнструмента) = Неопределено Тогда'
    yield f'\t\tВходнаяСхема = {method}();'
    for field in fields:
        # В anyOf с null у единственного содержательного варианта есть свои границы.
        props = schema['properties'][field]
        variants = [v for v in props.get('anyOf', []) if v.get('type') != 'null']
        if len(variants) == 1:
            props = {**variants[0], **props}
        for key in ('minimum', 'maximum', 'minLength', 'maxLength', 'minItems', 'maxItems', 'default'):
            if props.get(key) is not None:
                yield f'\t\tВходнаяСхема.properties.{field}.Вставить("{key}", {_literal(props[key])});'
    description = f'ОписаниеTool{suffix}()'
    if server and name == 'execute_code':
        # Серверный обработчик принимает только server, даже если прокси поддерживает клиент.
        yield '\t\tКонтексты = Новый Массив;'
        yield '\t\tКонтексты.Добавить("server");'
        yield '\t\tВходнаяСхема.properties.execution_context.Вставить("enum", Контексты);'
        yield '\t\tВходнаяСхема.properties.execution_context.Вставить("description", "Server only.");'
        description = _literal(tool['serverDescription'])
    yield '\t\tИнструменты.Добавить(СоздатьСхемуИнструмента(ИмяИнструмента,'
    yield f'\t\t\t{description}, ВходнаяСхема));'
    yield '\tКонецЕсли;'
    yield ''


def _handler(runtime, name, method):
    if not re.fullmatch(r'[A-Za-zА-Яа-яЁё_][\w]*', method):
        raise ValueError(f'Некорректное имя обработчика для {name}')
    path = runtime / 'tools' / (name + '.bsl')
    source = path.read_text(encoding='utf-8-sig').strip()
    if (not source.startswith(f'Функция {method}(Аргументы)\n')
            or not source.endswith('\nКонецФункции')
            or len(re.findall(r'(?im)^\s*(?:(?:Асинх\s+)?(?:Функция|Процедура)\b|КонецФункции\b)', source)) != 2
            or '// BEGIN GENERATED ' in source or '// END GENERATED ' in source):
        raise ValueError(f'Ожидалась одна функция {method}(Аргументы) в {path}')
    return '&НаКлиенте\n' + source


def _render_core(text, base, server, extensions=(), diagnostics=()):
    context = 'КонтекстРантайма.' if server else ''
    flags = re.findall(r'ИмяИнструмента = "(\w+)" Тогда Включен = '
                       + re.escape(context) + r'ИнструментВключен_(\w+);', text)
    names = [item['name'] for item in base]
    if not flags or sorted(k for k, _ in flags) != sorted(names):
        raise ValueError('Каталог не согласован с флагами инструментов EPF')
    for name, flag in flags:
        expected = 'findreferences' if name == 'find_references_to_object' else name.replace('_', '')
        if flag.casefold() != expected:
            raise ValueError(f'Неверный флаг доступности {name}')
    cache = context + 'КэшСхемИнструментов'
    registration = (['Функция ПолучитьСхемыИнструментов(КонтекстРантайма) Экспорт'] if server else
                    ['&НаКлиенте', 'Функция ПолучитьСхемыИнструментов()'])
    registration.extend([
        '',
        f'\tЕсли {cache} <> Неопределено Тогда',
        f'\t\tВозврат {cache};',
        '\tКонецЕсли;',
        '',
        '\tИнструменты = Новый Массив;',
    ])
    if server:
        registration.append('\tСерверныеИнструменты = КаталогИнструментовСервераMCP();')
    registration.append('')
    for item in base:
        registration.extend(_base_registration(text, item, server))
    for item in diagnostics:
        name = item['name']
        names.append(name)
        guard = 'СерверныеИнструменты.Найти(ИмяИнструмента) <> Неопределено И ' if server else ''
        registration.extend([
            f'\tИмяИнструмента = "{name}";',
            f'\tЕсли {guard}ПроверитьДоступностьИнструментаMCP({context[:-1] + ", " if context else ""}ИмяИнструмента) = Неопределено Тогда',
            '\t\tИнструменты.Добавить(СхемаДиагностикиMCP(ИмяИнструмента));',
            '\tКонецЕсли;',
        ])
    for item in extensions:
        names.append(item['name'])
        registration.append(f'\tИнструменты.Добавить(СхемаЧтения_{item["name"]}());')
    registration.extend([
        f'\t{cache} = Новый Структура("tools", Инструменты);',
        f'\tВозврат {cache};',
        '',
        'КонецФункции',
    ])
    text = _replace(text, 'RUNTIME CORE: ПолучитьСхемыИнструментов', '\n'.join(registration))
    directive = '' if server else '&НаКлиентеНаСервереБезКонтекста\n'
    return _replace(text, 'SERVER CORE: КаталогИменИнструментовMCP', '\n'.join([
        directive + 'Функция КаталогИменИнструментовMCP()',
        f'\tВозврат РазделитьСтрокуПоРазделителю("{",".join(names)}", ",");',
        'КонецФункции',
    ]))


def render_object(text, base, diagnostics=()):
    return _render_core(text, base, server=True, diagnostics=diagnostics)


def render_form(text, extensions, runtime=RUNTIME, base=None, diagnostics=()):
    """Сформировать статические вызовы обработчиков и схемы по единому каталогу."""
    if base is None:
        catalog = json.loads((RUNTIME.parents[1] / 'onec_mcp_toolkit_proxy/catalog.json').read_text(encoding='utf-8'))
        base = [item for item in catalog if item['scope'] == 'form']
    names = [item['name'] for item in base]

    # Валидация и вызов находятся на общем пути MCP и обоих прокси, после проверки
    # разрешений и до планировщика. Нет исполнения BSL, полученного от клиента.
    methods, calls, access, rest = [], [], [], []
    text = _replace(text, 'FORM TOOLS: METHODS', '')
    defined = {m.casefold() for m in re.findall(r'(?im)^\s*(?:Асинх\s+)?(?:Функция|Процедура)\s+(\w+)', text)}
    for item in extensions:
        name, handler = item['name'], item['handler']
        if (not re.fullmatch('[a-z][a-z0-9_]*', name) or name in names
                or name in {'set_approval_mode', 'get_channel_status'} or name.startswith('debug_')):
            raise ValueError(f'Недопустимое имя инструмента формы {name}')
        names.append(name)
        method = 'СхемаЧтения_' + name
        for identifier in (method, handler):
            if identifier.casefold() in defined:
                raise ValueError(f'Повтор метода формы {identifier}')
            defined.add(identifier.casefold())
        public = {k: item[k] for k in ('name', 'description', 'inputSchema')}
        methods.extend([
            f'&НаКлиенте\nФункция {method}()\n\tВозврат {_literal(public)};\nКонецФункции',
            _handler(runtime, name, handler),
        ])
        access.append(f'\tЕсли LifecycleТочноРавны(ИмяИнструмента, "{name}") Тогда Возврат Неопределено; КонецЕсли;')
        rest.extend([
            f'\tЕсли LifecycleТочноРавны(ИмяИнструмента, "{name}") Тогда',
            '\t\tВозврат СформироватьRESTОшибка(404, "Unknown tool");',
            '\tКонецЕсли;',
        ])
        calls.extend([
            f'\tЕсли LifecycleТочноРавны(Команда.tool, "{name}") Тогда',
            f'\t\tЕсли Не СоответствуетСхемеLifecycle(Команда.params, {method}().inputSchema) Тогда',
            '\t\t\tВозврат Новый Структура("success,error", Ложь, "invalid_params");',
            '\t\tКонецЕсли;',
            f'\t\tВозврат {handler}(Команда.params);',
            '\tКонецЕсли;',
        ])
    text = _render_core(text, base, server=False, extensions=extensions, diagnostics=diagnostics)
    for label, code in (('CALL', calls), ('ACCESS', access), ('REST', rest)):
        text = _replace(text, 'FORM TOOLS: ' + label, '\n'.join(code), '\t')
    return _replace(text, 'FORM TOOLS: METHODS', '\n\n'.join(methods))
