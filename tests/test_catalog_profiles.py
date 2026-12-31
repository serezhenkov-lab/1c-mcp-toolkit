"""Cross-check independent executor allowlists, without starting 1C or a proxy.

The DVC wire accepts three legacy jobs, seven optional reads, negotiated diagnostics and three opt-in controls.
Go SDK tests check the corresponding public catalogs, including local calls.
"""
import json
from pathlib import Path
import re
import unittest

from onec_mcp_toolkit_proxy.consumer_registry import HOST_TOOLS


ROOT = Path(__file__).resolve().parents[1]
EPF = ROOT / '1c/MCPToolkit/MCPToolkit'
GO = ROOT / 'go-proxy'
CPP = ROOT / 'native_components/MCPHttpTransport/src/dvc.cpp'


class CatalogProfilesTests(unittest.TestCase):
    def declaration(self, path, pattern):
        matches = re.findall(pattern, path.read_text(encoding='utf-8-sig'), re.S)
        self.assertEqual(len(matches), 1, f'Check the allowlist declaration in {path}: {pattern}')
        return matches[0].strip().rstrip(',')

    def test_server_host(self):
        server = self.declaration(
            EPF / 'Ext/ObjectModule.bsl',
            r'Функция\s+КаталогИнструментовСервераMCP\(\)\s+Возврат\s+'
            r'РазделитьСтрокуПоРазделителю\("([^"]+)",\s*","\);',
        )
        entries = self.declaration(GO / 'host.go', r'var\s+hostTools\s*=\s*map\[string\]bool\s*\{([^}]*)\}')
        pairs = json.loads('{' + entries + '}', object_pairs_hook=list)
        self.assertEqual(len(HOST_TOOLS), 9)
        self.assertCountEqual(server.split(','), HOST_TOOLS)
        self.assertCountEqual(pairs, [(name, True) for name in HOST_TOOLS])

    def test_dvc_loads_form_components_before_leaving_shared_proxy_startup(self):
        module = EPF / 'Forms/Форма/Ext/Form/Module.bsl'
        connect = self.declaration(module, r'Процедура\s+Подключиться\((.*?)\nКонецПроцедуры')
        shared, dvc = connect.split('Если ПодключениеКанала.Адрес = "dvc://" Тогда')
        for component, template in [('SyntaxHelp', 'SyntaxHelpReader'), ('ScreenCapture', 'ScreenCapture')]:
            with self.subTest(component=component):
                self.assertIn(f'"ПослеПодключенияМакета{component}Proxy"', shared)
                self.assertIn(f'"ВнешняяОбработка.MCPToolkit.Макет.{template}"', shared)
                self.assertIn(f'ПодключитьКомпоненту{component}Синхронно();', shared)
        # DVC still has its own event handler, not the file/HTTP poller.
        self.assertRegex(dvc, r'^\s*НачатьПодключениеDVC\(\);\s*Возврат;\s*КонецЕсли;')
        self.assertIn('ПодключитьОбработчикОжидания("ЦиклОпроса"', dvc)

    def test_dvc_keeps_a_reply_route_for_form_help_only(self):
        module = EPF / 'Forms/Форма/Ext/Form/Module.bsl'
        route = self.declaration(module, r'Функция\s+МаршрутКомандыКоннектора\(\)(.*?)\nКонецФункции')
        self.assertIn('Сеанс.Адрес <> "dvc://"', route)
        execute = self.declaration(module, r'Процедура\s+ВыполнитьПринятуюКоманду\((.*?)\nКонецПроцедуры')
        self.assertRegex(execute, r'КонтекстОтвета\.КомандаId = Команда\.id;\s*'
                                  r'КонтекстОтвета\.АдресПрокси = Маршрут\.Адрес;')
        self.assertRegex(execute, r'ВыполнитьКомандуСУчетомКонтекста\(Команда,\s*'
                                  r'\?\(Маршрут\.ОтложеннаяОбработка Или Команда\.tool = "get_bsl_syntax_help",\s*'
                                  r'КонтекстОтвета, Неопределено\)\);')
        self.assertRegex(execute, r'Если КонтекстОтвета\.Отложено Тогда\s*Возврат;\s*КонецЕсли;')

    def test_dvc_wire(self):
        reads = ['execute_query', 'get_metadata']
        jobs = reads + ['execute_code']
        controls = ['set_approval_mode', 'restart_1c_session', 'close_1c_session']
        extra = [
            'get_event_log', 'get_object_by_link', 'get_link_of_object', 'find_references_to_object',
            'get_access_rights', 'get_bsl_syntax_help', 'get_screenshot',
        ]

        diagnostics = [item['name'] for item in json.loads((GO / 'catalog.json').read_text(encoding='utf-8'))
                       if item['scope'] == 'diagnostic']
        # The native challenge compares whole arrays, including order.
        header = CPP.with_name('dvc_result.h')
        for key, expected in [('readTools', reads), ('allowedTools', jobs), ('formTools', jobs + extra),
                              ('controlTools', controls), ('diagnosticTools', diagnostics)]:
            names = self.declaration(header, rf'const\s+Json\s+{key}\s*=\s*\{{([^}}]+)\}}')
            self.assertEqual(json.loads('[' + names + ']'), expected)
        offer = self.declaration(CPP, r'\{"tools",\s*([^}]+)\}')
        self.assertEqual(offer, 'offeredTools')
        self.assertIn('offeredTools.push_back(name)', CPP.read_text(encoding='utf-8'))
        base = self.declaration(CPP, r'auto offeredTools=([^;]+);')
        self.assertEqual(''.join(base.split()), 'withControls(extended?formTools:allowedTools,controls)')
        selected = self.declaration(header, r'f\.formReads\s*=\s*([^;]+);')
        self.assertRegex(selected, r'^extended\s*&&\s*take\("form_reads_v1"\)$')
        direct = self.declaration(header, r'f\.directCode\s*=\s*([^;]+);')
        self.assertRegex(direct, r'^direct\s*&&\s*take\("direct_code_v1"\)$')
        accept = self.declaration(header, r'bool\s+acceptsTools\([^)]*\)\s*const\s*\{\s*return\s+([^;]+);')
        self.assertEqual(''.join(accept.split()), 'formReads?tools==withControls(withControls(formTools,controls),diagnostics):'
                         '(tools==withControls(allowedTools,controls)||(!directCode&&tools==withControls(readTools,controls)))')

        # Read the complete exclusion predicates. An extra clause, a changed
        # operator or a missing guard must fail, not yield a matching subset.
        go = GO / 'dvc_windows.go'
        names = self.declaration(go, r'var\s+dvcControls\s*=\s*\[\]string\{([^}]+)\}')
        self.assertEqual(json.loads('[' + names + ']'), controls)
        names = self.declaration(go, r'var\s+dvcFormReads\s*=\s*\[\]string\{([^}]+)\}')
        self.assertEqual(json.loads('[' + names + ']'), extra)
        self.assertEqual(self.declaration(go, r'const\s+dvcFormReadsCap\s*=\s*"([^"]+)"'), 'form_reads_v1')
        guard = self.declaration(go, r'extended\s*:=\s*(.*?)\s+m\.Tools\s*=')
        self.assertEqual(' '.join(guard.split()), 'slices.Contains(m.Caps, dvcFormReadsCap) && '
                         '!slices.ContainsFunc(dvcFormReads, func(name string) bool { return index[name] == nil })')
        full = self.declaration(go, r'm\.Tools\s*=\s*slices\.DeleteFunc\(m\.Tools,\s*'
                                    r'func\(v string\) bool\s*\{(.*?)\n\s*\}\)')
        diagnostic, full = full.split('}', 1)
        self.assertEqual(' '.join(diagnostic.split()), 'if slices.Contains(dvcDiagnostics, v) { return !extended || '
                         '!slices.Contains(m.Caps, "diag_"+v) || index[v] == nil || index[v].Scope != "diagnostic"')
        self.assertTrue(full.strip().startswith('return '))
        full = full.strip().removeprefix('return ')
        self.assertEqual(' '.join(full.split()), ' && '.join(
            [f'v != "{name}"' for name in jobs] + ['!(extended && slices.Contains(dvcFormReads, v))',
              '!(slices.Contains(dvcControls, v) && slices.Contains(m.Caps, v+"_v1") && index[v] != nil && '
              '(!dvcExit(v) || slices.Contains(m.Caps, "close_ack") && slices.Contains(m.Caps, "recovery_v1")))']))
        internal = self.declaration(go, r'if\s+c\.internalRead\s*\{\s*if\s+([^{}]+)\{')
        self.assertEqual(internal, '!dvcReadTool(c.tool)')
        allowed = self.declaration(go, r'func\s+dvcReadTool\(name string\) bool\s*\{\s*return\s+([^}]+)\}')
        self.assertEqual(' '.join(allowed.split()), ' || '.join(
            [f'name == "{name}"' for name in reads] + ['slices.Contains(dvcExtendedReads, name)']))

        # The form opts in locally and rejects any job outside the union.
        module = EPF / 'Forms/Форма/Ext/Form/Module.bsl'
        marker = self.declaration(module, r'СведенияDVC\.Вставить\("form_reads_v1",\s*([^)]+)\);')
        self.assertEqual(marker, 'Истина')
        flag = self.declaration(module, r'СведенияDVC\.Вставить\("direct_code_v1",\s*([^)]+)\);')
        self.assertEqual(flag, 'Истина')
        form = self.declaration(module, r'Задание\s*=\s*ПрочитатьJSON2\(СобытиеDVC\);\s*'
                                       r'(?://[^\n]*\n\s*)*Если\s+(.+?)\s+Тогда\s+ВызватьИсключение')
        self.assertCountEqual(re.split(r'\s+И\s+', form), [f'Задание.tool <> "{name}"' for name in jobs + extra + controls]
                              + ['РазрешенияДиагностикиMCP(Задание.tool) = Неопределено'])
        for name, value in zip(controls, ('Истина', 'ИнструментВключен_Restart1cSession', 'ИнструментВключен_Close1cSession')):
            self.assertEqual(self.declaration(module, rf'СведенияDVC\.Вставить\("{name}_v1",\s*([^)]+)\);'), value)

    def test_dvc_exit_requires_saved_receipt(self):
        module = EPF / 'Forms/Форма/Ext/Form/Module.bsl'
        prepare = self.declaration(module, r'Процедура ПодготовитьВыходDVC\(.*?\)(.*?)\nКонецПроцедуры')
        self.assertNotRegex(prepare, r'ЗапуститьПриложение|ЗавершитьРаботуСистемы|ВыполнитьПерезапускСессии')
        self.assertIn('"accepted", "unknown"', prepare)
        commit = self.declaration(module, r'Процедура ПрименитьВыходDVC\(Ид\)(.*?)\nКонецПроцедуры')
        order = [commit.index(token) for token in ('LifecycleТочноРавны(Ожидание.Ид, Ид)', 'Удалить("ВыходDVC")',
                 'ПроверитьДоступностьИнструментаMCP', '"commit_exit"', 'ОтключитьсяОтСервера()', 'Не Сеанс.КаналОсвобожден',
                 'ВыполнитьПерезапускСессии(Ид)', 'ЗавершитьСтаруюСессиюПослеОтвета()')]
        self.assertEqual(order, sorted(order))
        restart = self.declaration(module, r'Процедура ВыполнитьПерезапускСессии\(.*?\)(.*?)\nКонецПроцедуры')
        self.assertIn('connection_settings.proxy = "dvc://"', restart)
        self.assertIn('connection_settings.channel = ПерезапускDVC.Маршрут.Канал', restart)
