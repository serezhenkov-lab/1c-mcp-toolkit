"""Prepare a test-only copy for epf-build. No product or configuration edits."""
import argparse
import base64
from pathlib import Path
import shutil
import tempfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]


def prepare(report=None):
    folder = Path(tempfile.mkdtemp(prefix='diagnostic-epf-', dir=ROOT / '.local')) / 'src'
    shutil.copytree(ROOT / '1c/MCPToolkit', folder)
    data = ''
    if report:
        if (not report.resolve(strict=True).is_relative_to(ROOT / '.local')
                or report.name != 'DiagnosticReport.erf' or report.stat().st_size > 65536):
            raise ValueError('Use a small, isolated DiagnosticReport.erf')
        data = base64.b64encode(report.read_bytes()).decode('ascii')
    xml = folder / 'MCPToolkit/Forms/ПодробностиЗаписиЖурнала/Ext/Form.xml'
    text = xml.read_text(encoding='utf-8')
    anchor = '<InputField name="ПолеНачало"'
    if text.count(anchor) != 1:
        raise ValueError('Expected the original header group')
    button = ('<Button name="КонтрольнаяКнопка" id="90"><Type>UsualButton</Type>'
              '<CommandName>Form.StandardCommand.Close</CommandName>'
              '<ExtendedTooltip name="ПодсказкаКнопки" id="91"/></Button>')
    xml.write_text(text.replace(anchor, button + anchor), encoding='utf-8')
    for name, suffix in [('Ext/ObjectModule.bsl', 'fixture.bsl'),
                         ('Forms/Форма/Ext/Form/Module.bsl', 'client_fixture.bsl')]:
        path = folder / 'MCPToolkit' / name
        text = path.read_text(encoding='utf-8')
        if suffix == 'client_fixture.bsl':
            anchor = 'Процедура ПриОткрытии(Отказ)'
            if text.count(anchor) != 1:
                raise ValueError('Form startup has changed')
            text = text.replace(anchor, anchor + '\n\tПодключитьОбработчикОжидания("ОткрытьПримерыДиагностики", 2, Истина);')
            hook = 'Если Не Вход.Свойство("instance_id") Тогда'
            if text.count(hook) != 1:
                raise ValueError('Diagnostic list has changed')
            text = text.replace(hook, hook + '\n\t\t\tДанные.Вставить("test_dcs", КонтрольДоступаСКД());')
        text += '\n' + (HERE / suffix).read_text(encoding='utf-8').replace('__TEST_REPORT__', data)
        path.write_text(text, encoding='utf-8')
    return folder / 'MCPToolkit.xml'


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--report', type=Path)
    print(prepare(parser.parse_args().report))
