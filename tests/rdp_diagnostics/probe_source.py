"""Generate test-only sources in a new directory. Never patch the shipping EPF."""
from pathlib import Path
import json
import shutil
import sys

repo = Path(__file__).resolve().parents[2]
work = Path(sys.argv[1]).resolve()
work.mkdir(exist_ok=False)
shutil.copytree(repo / "1c/MCPToolkit", work / "epf")
form = work / "epf/MCPToolkit/Forms/Форма/Ext/Form/Module.bsl"
src = form.read_text(encoding="utf-8-sig")


def replace_once(text, before, after):
    if text.count(before) != 1:
        raise RuntimeError("Probe injection point changed: " + before)
    return text.replace(before, after)


# Test-only virtual server time for a 60-second command. No OS clock changes.
check = "Если Команда.expires_at <= ВремяФайловогоКаналаUTC() Тогда"
src = replace_once(src, check, """НаСтендеUTC = ВремяФайловогоКаналаUTC();
			Если Команда.tool = "execute_query" Тогда
				НачалоОтсчета = Дата(Команда.expires_at) - 60;
				ТекстПробы = Команда.params.query;
				Если ТекстПробы = "ВЫБРАТЬ 1 КАК ЧасыВперед" Тогда
					НаСтендеUTC = Формат(НачалоОтсчета + 1 + 90, "ДФ=yyyyMMddHHmmss");
				ИначеЕсли ТекстПробы = "ВЫБРАТЬ 2 КАК ЧасыНазад" Тогда
					НаСтендеUTC = Формат(НачалоОтсчета + 70 - 90, "ДФ=yyyyMMddHHmmss");
				ИначеЕсли ТекстПробы = "ВЫБРАТЬ 3 КАК Граница" Тогда
					НаСтендеUTC = Формат(НачалоОтсчета + 60, "ДФ=yyyyMMddHHmmss");
				КонецЕсли;
			КонецЕсли;
			Если Команда.expires_at <= НаСтендеUTC Тогда""")
anchor = "Функция ВыполнитьКомандуСУчетомКонтекста(Команда, КонтекстВыполненияКоманды = Неопределено)"
src = replace_once(src, anchor, anchor + r'''
	Если Команда.tool = "execute_query" И КаталогиФайловыхЗаданий <> Неопределено Тогда
		ПробаСтенда = КаталогиФайловыхЗаданий.Получить(Команда.id);
		Если ПробаСтенда <> Неопределено Тогда
			МеткаСтенда = Новый ТекстовыйДокумент;
			МеткаСтенда.УстановитьТекст("entered");
			МеткаСтенда.Записать(ПробаСтенда.Каталог + "\" + Команда.id + ".entered-" + Строка(Новый УникальныйИдентификатор));
		КонецЕсли;
	КонецЕсли;''')
form.write_text(src, encoding="utf-8-sig")
catalog = repo / "go-proxy/catalog.go"
test_file = work / "catalog.go"
test_file.write_text(replace_once(catalog.read_text(encoding="utf-8"), "duration := 180 * time.Second",
                                  "duration := 60 * time.Second"), encoding="utf-8")
(work / "overlay.json").write_text(json.dumps({"Replace": {str(catalog): str(test_file)}}), encoding="utf-8")
