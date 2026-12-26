"""Синхронизация встроенного HTTP и выбранных общих методов MCPToolkit."""
import argparse
import json
from pathlib import Path
import re
import sys

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))
from onec_mcp_toolkit_proxy.approval_control import SET_APPROVAL_MODE_SCHEMA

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


def render(runtime=RUNTIME):
    approval_schema = json.dumps(SET_APPROVAL_MODE_SCHEMA, ensure_ascii=False, separators=(',', ':')).replace('"', '""')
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


def generate(text, is_form, runtime=RUNTIME):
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
        expected = render(runtime)
        start, stop = marked_block(expected, 'EMBEDDED LIFECYCLE')
        text = text[:left] + expected[start:stop] + text[right:]
    return text


def synchronize(check, form=FORM, obj=OBJECT, runtime=RUNTIME):
    changes = []
    for path, is_form in ((form, True), (obj, False)):
        original = path.read_bytes()
        newline = '\r\n' if b'\r\n' in original else '\n'
        # В форме есть BOM, в объекте его нет. Сохраняем исходный формат каждого файла.
        text = original.decode('utf-8').replace(newline, '\n')
        result = generate(text, is_form, runtime)
        if text != result:
            if '\r' in text or (newline == '\r\n' and b'\n' in original.replace(b'\r\n', b'')):
                raise ValueError(f'Смешанные переводы строк в {path}')
            changes.append((path, original, result.replace('\n', newline).encode('utf-8')))
    if check and changes:
        raise ValueError('Запустите python 1c/runtime/generate.py для ' +
                         ', '.join(str(path) for path, _, _ in changes))
    for path, original, result in changes:
        if path.read_bytes() != original:
            raise ValueError(f'Файл изменился во время генерации {path}')
        path.write_bytes(result)


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--check', action='store_true')
    args = parser.parse_args()
    try:
        synchronize(args.check)
    except ValueError as exc:
        parser.error(str(exc))
