"""Проверки генерации без 1С. Запись разрешена только во временные копии."""
from importlib import import_module
from pathlib import Path
import shutil
from tempfile import TemporaryDirectory
import unittest


generator = import_module('1c.runtime.generate')
QUERY = 'Функция ВыполнитьЗапрос(ТекстЗапроса, ПараметрыЗапроса, Лимит, ВключитьСхему = Ложь)'
VALIDATE = 'Функция ПроверитьИНормализоватьАргументыИнструмента(ИмяИнструмента, АргументыЗапроса)'


class RuntimeGenerationTests(unittest.TestCase):
    def setUp(self):
        temp = TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.runtime = Path(temp.name)
        self.form = self.runtime / 'Module.bsl'
        self.obj = self.runtime / 'ObjectModule.bsl'
        shutil.copyfile(generator.FORM, self.form)
        shutil.copyfile(generator.OBJECT, self.obj)
        for source in generator.RUNTIME.glob('*.bsl'):
            shutil.copyfile(source, self.runtime / source.name)

    def sync(self, check=False):
        generator.synchronize(check, self.form, self.obj, self.runtime)

    def snapshot(self):
        return self.form.read_bytes(), self.obj.read_bytes()

    def test_two_passes_are_byte_identical_to_current_modules(self):
        before = self.snapshot()
        self.sync()
        first = self.snapshot()
        self.sync()
        self.assertEqual(before, first)
        self.assertEqual(first, self.snapshot())
        self.sync(check=True)
        form, obj = (path.read_text(encoding='utf-8-sig') for path in (self.form, self.obj))
        self.assertIn('&НаСервереБезКонтекста\n' + QUERY + '\n', form)
        self.assertIn('&НаКлиентеНаСервереБезКонтекста\n' + VALIDATE + '\n', form)
        self.assertIn('\n' + QUERY + '\n', obj)
        self.assertIn('\n' + VALIDATE + ' Экспорт\n', obj)

    def test_detect_and_restore_one_sided_changes_without_touching_neighbors(self):
        for path, old, new in (
            (self.obj, QUERY, QUERY.replace('Ложь', 'Истина')),
            (self.obj, VALIDATE + ' Экспорт', VALIDATE),
            (self.form, QUERY, QUERY + ' Экспорт'),
            (self.form, VALIDATE, VALIDATE + '\n\tВозврат Неопределено;'),
        ):
            with self.subTest(module=path.name, change=new):
                original = self.snapshot()
                data = path.read_bytes()
                newline = '\r\n' if b'\r\n' in data else '\n'
                path.write_bytes(data.replace(old.encode(), new.replace('\n', newline).encode(), 1))
                modified = self.snapshot()
                with self.assertRaisesRegex(ValueError, path.name):
                    self.sync(check=True)
                self.assertEqual(modified, self.snapshot())
                self.sync()
                self.assertEqual(original, self.snapshot())

    def test_common_edit_only_changes_the_two_selected_functions_in_each_module(self):
        # LF и CRLF, с BOM и без него. Пользовательский текст даже после lifecycle сохраняется.
        for path, newline in ((self.form, b'\n'), (self.obj, b'\r\n')):
            data = path.read_bytes().replace(b'\r\n', b'\n') + b'// local\n'
            path.write_bytes(data.replace(b'\n', newline))
        expected = []
        for path in (self.form, self.obj):
            data = path.read_bytes()
            for method in (QUERY, VALIDATE):
                old = method + (' Экспорт' if path == self.obj and method == VALIDATE else '')
                new = old + ('\r\n' if path == self.obj else '\n') + '\t// test'
                data = data.replace(old.encode(), new.encode(), 1)
            expected.append(data)
        for filename in ('execute_query.bsl', 'validate_tool_arguments.bsl'):
            path = self.runtime / filename
            text = path.read_text(encoding='utf-8')
            path.write_text(text.replace('\n', '\n\t// test\n', 1), encoding='utf-8')
        self.sync()
        self.assertEqual(tuple(expected), self.snapshot())
        self.sync()
        self.sync(check=True)
        self.assertEqual(tuple(expected), self.snapshot())

    def test_bad_boundaries_or_context_abort_before_writing(self):
        for path, old, new in (
            (self.form, '&НаСервереБезКонтекста\n' + QUERY, '&НаКлиенте\n' + QUERY),
            (self.form, '// END GENERATED SERVER CORE: ВыполнитьЗапрос', '// missing'),
            (self.form, '// END EMBEDDED LIFECYCLE', '// missing'),
            (self.obj, QUERY, '&НаСервереБезКонтекста\n' + QUERY),
            (self.obj, QUERY, QUERY + '\n' + QUERY),
        ):
            with self.subTest(module=path.name, problem=new):
                original = path.read_bytes()
                text = path.read_text(encoding='utf-8')
                path.write_text(text.replace(old, new, 1), encoding='utf-8')
                before = self.snapshot()
                with self.assertRaises(ValueError):
                    self.sync()
                self.assertEqual(before, self.snapshot())
                path.write_bytes(original)

    def test_missing_end_cannot_consume_next_function_or_update_other_module(self):
        obj = self.obj.read_text(encoding='utf-8')
        start = obj.index(QUERY)
        self.obj.write_text(obj[:start] + obj[start:].replace('КонецФункции', '', 1), encoding='utf-8')
        self.form.write_bytes(self.form.read_bytes().replace(QUERY.encode(), (QUERY + ' Экспорт').encode()))
        before = self.snapshot()
        with self.assertRaisesRegex(ValueError, 'ВыполнитьЗапрос'):
            self.sync()
        self.assertEqual(before, self.snapshot())

    def test_mixed_line_endings_are_not_rewritten(self):
        edited = self.obj.read_bytes().replace(b'\r\n', b'\n')
        self.obj.write_bytes(edited.replace(QUERY.encode(), (QUERY + '\r\n\t// test').encode()))
        before = self.snapshot()
        with self.assertRaisesRegex(ValueError, 'переводы строк'):
            self.sync()
        self.assertEqual(before, self.snapshot())

    def test_reference_search_drift_is_detected_in_both_paths(self):
        for module in (self.form, self.obj):
            with self.subTest(module=module.name):
                original = self.snapshot()
                data = module.read_bytes()
                marker = 'Формат(Лимит + 1, "ЧГ=")'.encode()
                self.assertEqual(data.count(marker), 1)
                module.write_bytes(data.replace(marker, 'Формат(Лимит, "ЧГ=")'.encode()))
                with self.assertRaisesRegex(ValueError, module.name):
                    self.sync(check=True)
                self.sync()
                self.assertEqual(original, self.snapshot())

    def test_existing_lifecycle_is_still_managed_with_local_suffix_preserved(self):
        data = self.form.read_bytes()
        self.form.write_bytes(data + b'// local' + (b'\r\n' if b'\r\n' in data else b'\n'))
        original = self.snapshot()
        old = 'Функция СхемаУправленияРазрешениямиMCP()'.encode()
        self.form.write_bytes(self.form.read_bytes().replace(old, old + b' // drift', 1))
        with self.assertRaisesRegex(ValueError, self.form.name):
            self.sync(check=True)
        self.sync()
        self.assertEqual(original, self.snapshot())
