"""Compatibility and AC-07. All modifications are confined to a disposable copy."""
from importlib import import_module
import json
from pathlib import Path
import shutil
from tempfile import TemporaryDirectory
import unittest

from jsonschema import Draft202012Validator

gen = import_module('1c.runtime.generate')
PROBE = {
    'name': 'catalog_probe', 'scope': 'form_read', 'handler': 'ПроверитьКаталогMCP',
    'description': 'Return the supplied test value without modifying the database.',
    'inputSchema': {
        'type': 'object', 'properties': {'value': {'type': 'string'}},
        'required': ['value'], 'additionalProperties': False,
    },
    'outputSchema': {
        'type': 'object', 'properties': {'result': {'type': 'object'}}, 'required': ['result'],
    },
}
HANDLER = '''Функция ПроверитьКаталогMCP(Аргументы)
    Возврат Новый Структура("success,data", Истина, Аргументы.value);
КонецФункции
'''


def add_probe(source, runtime):
    """The only manual additions to production sources in the acceptance fixture."""
    rows = gen.read_catalog(source)
    rows.append(PROBE)
    source.write_text(json.dumps(rows, indent=2, ensure_ascii=False) + '\n', encoding='utf-8')
    folder = runtime / 'tools'
    folder.mkdir(exist_ok=True)
    with (folder / 'catalog_probe.bsl').open('x', encoding='utf-8') as out:
        out.write(HANDLER)


class CatalogGenerationTests(unittest.TestCase):
    def setUp(self):
        work = TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.root = Path(work.name)
        self.source = self.root / 'catalog.json'
        self.go = self.root / 'go.json'
        self.form = self.root / 'form.bsl'
        self.obj = self.root / 'object.bsl'
        for src, dst in ((gen.CATALOG, self.source), (gen.GO_CATALOG, self.go),
                         (gen.FORM, self.form), (gen.OBJECT, self.obj)):
            shutil.copyfile(src, dst)
        shutil.copytree(gen.RUNTIME, self.root / 'runtime')

    def sync(self, check=False):
        gen.synchronize(check, self.form, self.obj, self.root / 'runtime',
                        source=self.source, go=self.go)

    def test_dvc_diagnostics_use_form_permissions_and_reach_dispatcher(self):
        form = self.form.read_text(encoding='utf-8-sig')
        offer = form.split('СведенияDVC.Вставить("form_reads_v1"', 1)[1].split('StartDvcWithDetails', 1)[0]
        self.assertIn('Из ВозможностиФормыПрокси(Ложь)', offer)
        self.assertIn('СведенияDVC.Вставить(Возможность, Истина)', offer)
        guard = form.split('Задание = ПрочитатьJSON2(СобытиеDVC)', 1)[1].split('ОбработатьКоманду(Задание)', 1)[0]
        self.assertIn('И РазрешенияДиагностикиMCP(Задание.tool) = Неопределено Тогда', guard)
        permissions = form.split('Функция РазрешенияДиагностикиMCP(Имя)', 1)[1].split('КонецФункции', 1)[0]
        for tool in gen.read_catalog(self.source):
            if tool['scope'] == 'diagnostic':
                self.assertIn(f'Если Имя = "{tool["name"]}" Тогда', permissions)

    def snapshot(self):
        return {p: p.read_bytes() for p in self.root.rglob('*') if p.is_file()}

    def test_add_one_form_reader(self):
        self.sync(check=True)
        original = self.snapshot()
        add_probe(self.source, self.root / 'runtime')
        edited = self.snapshot()
        self.assertEqual({p for p in edited if edited[p] != original.get(p)},
                         {self.source, self.root / 'runtime/tools/catalog_probe.bsl'})
        with self.assertRaisesRegex(ValueError, 'form.bsl'):
            self.sync(check=True)
        self.assertEqual(edited, self.snapshot())
        self.sync()
        generated = self.snapshot()
        self.assertEqual({p for p in generated if generated[p] != edited.get(p)}, {self.go, self.form})
        self.sync()
        self.sync(check=True)
        self.assertEqual(generated, self.snapshot())
        tools = gen.read_catalog(self.go)
        self.assertEqual(tools[:-1], json.loads(original[self.go]))
        self.assertEqual(tools[-1], {k: v for k, v in PROBE.items() if k != 'handler'})
        bsl = self.form.read_text(encoding='utf-8-sig')
        self.assertEqual(bsl.count('Инструменты.Добавить(СхемаЧтения_catalog_probe());'), 1)
        self.assertEqual(bsl.count('Возврат ПроверитьКаталогMCP(Команда.params);'), 1)
        self.assertIn('СоответствуетСхемеLifecycle(Команда.params, СхемаЧтения_catalog_probe()', bsl)
        self.assertNotIn('catalog_probe', self.obj.read_text(encoding='utf-8-sig'))
        self.source.write_bytes(original[self.source])
        self.sync()
        for path in (self.form, self.obj, self.go):
            self.assertEqual(path.read_bytes(), original[path])

    def test_reject_invalid_extensions_before_writing(self):
        add_probe(self.source, self.root / 'runtime')
        for patch in ({'name': 'list_channels'}, {'scope': 'operation'}, {'handler': 'Foo()'},
                      {'name': 'debug_extra'}, {'name': '../other'}, {'name': 'execute_code'},
                      {'inputSchema': dict(PROBE['inputSchema'], additionalProperties=True)},
                      {'inputSchema': dict(PROBE['inputSchema'], required=['missing'])}):
            with self.subTest(patch=patch):
                self.source.write_text(json.dumps(gen.read_catalog() + [dict(PROBE, **patch)]), encoding='utf-8')
                before = self.snapshot()
                with self.assertRaises(ValueError):
                    self.sync()
                self.assertEqual(before, self.snapshot())

    def test_drift_and_isolated_approval_policy(self):
        go = {t['name']: t for t in gen.read_catalog(self.go)}
        for item in gen.read_catalog(self.source):
            other = go[item['name']]
            if item['scope'] == 'approval':
                self.assertEqual(item['inputSchema'], other['validationSchema'])
                self.assertEqual(other['inputSchema']['properties']['mode']['enum'], ['deny', 'ask'])
            else:
                self.assertEqual(item['inputSchema'], other['inputSchema'])
            self.assertEqual(item['outputSchema'], other['outputSchema'])
            Draft202012Validator.check_schema(other['inputSchema'])
            Draft202012Validator.check_schema(other['outputSchema'])
        for path in (self.go, self.form, self.obj):
            with self.subTest(path=path.name):
                baseline = path.read_bytes()
                path.write_bytes(baseline.replace(b'"minLength"', b'"lostLength"'))
                with self.assertRaisesRegex(ValueError, path.name):
                    self.sync(check=True)
                self.sync()
                self.assertEqual(path.read_bytes(), baseline)
