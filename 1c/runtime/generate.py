"""Синхронизация каталога, встроенного HTTP и общих методов MCPToolkit."""
import argparse
from copy import deepcopy
from importlib import import_module
import json
from pathlib import Path
import re
import sys

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))
from onec_mcp_toolkit_proxy.catalog import public_schema, read_catalog

catalog_epf = import_module('1c.runtime.catalog_epf')
CATALOG = ROOT / 'onec_mcp_toolkit_proxy/catalog.json'
GO_CATALOG = ROOT / 'go-proxy/catalog.json'

RUNTIME = Path(__file__).resolve().parent
MODULES = ROOT / '1c/MCPToolkit/MCPToolkit'
FORM = MODULES / 'Forms/Форма/Ext/Form/Module.bsl'
OBJECT = MODULES / 'Ext/ObjectModule.bsl'

# Имя метода, исходник, метка формы, директива формы, экспорт объекта.
METHODS = (
    ('ВыполнитьЗапрос', 'execute_query.bsl', 'SERVER', '&НаСервереБезКонтекста', False),
    ('ПроверитьИНормализоватьАргументыИнструмента', 'validate_tool_arguments.bsl',
     'RUNTIME', '&НаКлиентеНаСервереБезКонтекста', True),
)
REFERENCE_METHODS = (
    'НовыйБюджетЧтенияMCP', 'МожноПродолжатьЧтениеMCP', 'ВместитьВБюджетЧтенияMCP',
    'НайтиСсылкиНаОбъект', 'НайтиКандидатовПолей', 'ПроверитьКоллекциюМетаданных',
    'ПроверитьКоллекциюРегистров', 'ПрошелФильтрМетаданныхПоиска', 'ЗапроситьСсылкиВКандидате',
    'ДобавитьПолеПоискаMCP',
)
BOUNDARY = re.compile(r'(?im)^[ \t]*(?:(?:Асинх[ \t]+)?(?:Функция|Процедура)\b'
                      r'|// END GENERATED|Конец(?:Функции|Процедуры)$)')


def render(runtime=RUNTIME, catalog=None):
    approval = next(t for t in (catalog if catalog is not None else read_catalog()) if t['scope'] == 'approval')
    approval_schema = json.dumps(public_schema(approval), ensure_ascii=False, separators=(',', ':')).replace('"', '""')
    text = '&НаКлиенте\nФункция СхемаУправленияРазрешениямиMCP()\n\tВозврат ПрочитатьJSON2("' + approval_schema + '");\nКонецФункции\n'
    for name in ('embedded_lifecycle.bsl', 'embedded_compaction.bsl', 'approval_control.bsl'):
        text += '\n' + (runtime / name).read_text(encoding='utf-8-sig')
    return '\n// BEGIN EMBEDDED LIFECYCLE\n' + text.rstrip() + '\n// END EMBEDDED LIFECYCLE\n'


def marked_block(text, label):
    begin = '\n// BEGIN ' + label + '\n'
    end = '\n// END ' + label + '\n'
    if text.count(begin) != 1 or text.count(end) != 1 or text.index(begin) >= text.index(end):
        raise ValueError(f'Повреждены границы {label}')
    return text.index(begin) + len(begin), text.index(end) + 1


def method_span(text, name):
    # Прерываемся, если до завершения встретился следующий метод.
    starts = list(re.finditer(rf'(?im)^[ \t]*(Функция|Процедура)[ \t]+{name}[ \t]*\(', text))
    if len(starts) != 1:
        raise ValueError(f'Ожидалось одно определение {name}')
    end = BOUNDARY.search(text, starts[0].end())
    closing = 'КонецФункции' if starts[0][1] == 'Функция' else 'КонецПроцедуры'
    if not end or end.group() != closing:
        raise ValueError(f'Повреждена граница метода {name}')
    return starts[0].start(), end.end()


def sources(runtime):
    for name, filename, group, directive, export in METHODS:
        source = (runtime / filename).read_text(encoding='utf-8-sig').rstrip('\n')
        header, body = source.split('\n', 1)
        if (not header.startswith(f'Функция {name}(') or not header.endswith(')')
                or method_span(source, name) != (0, len(source))):
            raise ValueError(f'Неверный исходный фрагмент {filename}')

        yield name, source, group, directive, export

    search = (runtime / 'reference_search.bsl').read_text(encoding='utf-8-sig')
    offset = 0
    for name in REFERENCE_METHODS:
        start, stop = method_span(search, name)
        if search[offset:start].strip() or start < offset:
            raise ValueError(f'Неизвестный фрагмент перед {name}')
        yield name, search[start:stop], 'SERVER', '&НаСервереБезКонтекста', False
        offset = stop
    if search[offset:].strip():
        raise ValueError('Лишний текст в reference_search.bsl')


def check_catalog(entries):
    # Only an explicitly declared form reader participates in automatic registration.
    # Existing server and DVC allowlists remain independent of the public catalog.
    reserved = {'list_channels', 'get_channel_status', 'request_clock_probe', 'get_operation_by_request_id'}
    special = {'set_approval_mode': 'approval', 'get_operation': 'operation', 'execute_code_operation': 'operation'}
    if not special.keys() <= {t['name'] for t in entries}:
        raise ValueError('Отсутствует описание операции или управления разрешениями')
    for item in entries:
        name = item['name']
        if (not re.fullmatch('[a-z][a-z0-9_]{0,63}', name) or name in reserved or name.startswith('debug_')
                or not item.get('description') or 'validationSchema' in item):
            raise ValueError(f'Недопустимое описание команды {name}')
        if item.get('scope') == 'diagnostic':
            if (name not in DIAGNOSTICS or item.get('requires') != DIAGNOSTICS[name]
                    or 'handler' in item or item['inputSchema'].get('additionalProperties') is not False):
                raise ValueError(f'Недопустимая диагностика {name}')
            continue
        scope = special.get(name, 'form_read' if 'handler' in item else 'form')
        if item.get('scope') != scope or ('handler' in item) != (scope == 'form_read'):
            raise ValueError(f'Проверьте область выполнения {name}')
        if scope != 'form_read':
            continue
        schema = item['inputSchema']
        fields = schema.get('properties', {})
        required = schema.get('required', [])
        if (schema.get('type') != 'object' or schema.get('additionalProperties') is not False
                or set(schema) - {'type', 'properties', 'required', 'additionalProperties', 'description', 'title'}
                or 'properties' not in schema or not isinstance(fields, dict) or not isinstance(required, list)
                or len(set(required)) != len(required) or not set(required) <= fields.keys()):
            raise ValueError(f'Ожидалась закрытая схема параметров команды {name}')
        # 1С Структура ignores case. Reject ambiguous names and unsupported JSON Schema
        # keywords instead of silently skipping checks on the embedded route.
        if len({k.casefold() for k in fields}) != len(fields):
            raise ValueError(f'Совпадающие имена параметров {name}')
        for key, field in fields.items():
            allowed = {'type', 'description', 'title', 'enum'}
            kind = field.get('type')
            if kind == 'string':
                allowed.update(('minLength', 'maxLength'))
            elif kind in ('number', 'integer'):
                allowed.update(('minimum', 'maximum'))
            elif kind != 'boolean':
                raise ValueError(f'Неподдерживаемый тип {name}.{key}')
            if not re.fullmatch('[a-z][a-z0-9_]*', key) or set(field) - allowed:
                raise ValueError(f'Неподдерживаемое поле {name}.{key}')


def go_catalog(entries):
    tools = deepcopy(entries)
    for item in tools:
        item.pop('handler', None)  # Static dispatch belongs to the EPF.
        if item['name'] == 'set_approval_mode':
            # A legacy caller still receives the specific explanation from Go.
            item['validationSchema'] = deepcopy(item['inputSchema'])
            item['inputSchema']['properties']['mode']['enum'] = ['deny', 'ask']
            item['description'] = ('Set deny or ask for this Toolkit session. To allow dangerous '
                                   'operations for the session, select the mode in the 1C form.')
    return json.dumps(tools, ensure_ascii=False, indent=2, allow_nan=False) + '\n'


DIAGNOSTICS = {
    'inspect_document': ['get_object_by_link', 'get_metadata', 'execute_query'],
    'compare_objects': ['get_object_by_link', 'get_metadata', 'execute_query'],
    'analyze_query': ['execute_query'],
    'get_background_jobs': ['get_event_log'],
    'explain_access': ['get_access_rights'],
    'inspect_form': ['get_screenshot'],
}
CLIENT_READS = {'inspect_form'}


def diagnostic_code(runtime, diagnostics, is_form):
    # Static call sites stay in BSL. The catalog only supplies schemas and dependencies.
    shared = '&НаКлиентеНаСервереБезКонтекста\n' if is_form else ''
    parts = []
    for method, values in (
        ('СхемаДиагностикиMCP', [public_schema(row) for row in diagnostics]),
        ('РазрешенияДиагностикиMCP', [row['requires'] for row in diagnostics]),
    ):
        lines = [shared + f'Функция {method}(Имя)']
        for row, value in zip(diagnostics, values):
            lines.append(f'\tЕсли Имя = "{row["name"]}" Тогда Возврат {catalog_epf._literal(value)}; КонецЕсли;')
        parts.append('\n'.join(lines + ['\tВозврат Неопределено;', 'КонецФункции']))
    for file, directive in (('diagnostic_contract', shared), ('diagnostics', '&НаСервереБезКонтекста\n' if is_form else '')):
        body = (runtime / (file + '.bsl')).read_text(encoding='utf-8-sig').strip()
        if '// BEGIN GENERATED' in body or '// END GENERATED' in body or re.search(r'(?m)^\s*&', body):
            raise ValueError(f'Недопустимая граница или директива в {file}')
        parts.append(re.sub(r'(?m)^(?=Функция |Процедура )', directive, body))
    return '\n\n'.join(parts)


def generate(text, is_form, runtime=RUNTIME, catalog=None):
    if catalog is None:
        catalog = read_catalog()
    base = [t for t in catalog if t['scope'] == 'form']
    diagnostics = [t for t in catalog if t['scope'] == 'diagnostic' and (is_form or t['name'] not in CLIENT_READS)]
    text = catalog_epf._replace(text, 'DIAGNOSTICS', diagnostic_code(runtime, diagnostics, is_form))
    for name, source, group, directive, export in sources(runtime):
        start, stop = method_span(text, name)
        if is_form:
            left, right = marked_block(text, f'GENERATED {group} CORE: {name}')
            if text[left:start] != directive + '\n' or stop + 1 != right:
                raise ValueError(f'Проверьте директиву и границы метода формы {name}')
        else:
            # Директивы формы не должны попадать в модуль объекта.
            previous = next((line.strip() for line in reversed(text[:start].splitlines())
                             if line.strip() and not line.lstrip().startswith('//')), '')
            if previous.startswith('&'):
                raise ValueError(f'Неожиданная директива метода объекта {name}')
            if export:
                header, body = source.split('\n', 1)
                source = header + ' Экспорт\n' + body
        text = text[:start] + source + text[stop:]

    if is_form:
        left, right = marked_block(text, 'EMBEDDED LIFECYCLE')
        expected = render(runtime, catalog)
        start, stop = marked_block(expected, 'EMBEDDED LIFECYCLE')
        text = text[:left] + expected[start:stop] + text[right:]
        extensions = [t for t in catalog if t['scope'] == 'form_read']
        text = catalog_epf.render_form(text, extensions, runtime, base, diagnostics)
    else:
        text = catalog_epf.render_object(text, base, diagnostics)
    return text


def synchronize(check, form=FORM, obj=OBJECT, runtime=RUNTIME, *, source=CATALOG, go=None):
    changes = []
    catalog = read_catalog(source)
    check_catalog(catalog)
    for path, is_form in ((form, True), (obj, False)):
        original = path.read_bytes()
        newline = '\r\n' if b'\r\n' in original else '\n'
        # В форме есть BOM, в объекте его нет. Сохраняем исходный формат каждого файла.
        text = original.decode('utf-8').replace(newline, '\n')
        result = generate(text, is_form, runtime, catalog)
        if text != result:
            if '\r' in text or (newline == '\r\n' and b'\n' in original.replace(b'\r\n', b'')):
                raise ValueError(f'Смешанные переводы строк в {path}')
            changes.append((path, original, result.replace('\n', newline).encode('utf-8')))
    if go is not None:
        original = go.read_bytes() if go.exists() else None
        newline = '\r\n' if original and b'\r\n' in original else '\n'
        result = go_catalog(catalog).replace('\n', newline).encode('utf-8')
        if original != result:
            changes.append((go, original, result))
    if check and changes:
        raise ValueError('Запустите python 1c/runtime/generate.py для ' +
                         ', '.join(str(path) for path, _, _ in changes))
    for path, original, result in changes:
        if (path.read_bytes() if path.exists() else None) != original:
            raise ValueError(f'Файл изменился во время генерации {path}')
        path.write_bytes(result)


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--check', action='store_true')
    args = parser.parse_args()
    try:
        synchronize(args.check, go=GO_CATALOG)
    except ValueError as exc:
        parser.error(str(exc))
