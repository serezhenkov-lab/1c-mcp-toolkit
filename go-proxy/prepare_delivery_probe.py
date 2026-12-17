"""Build input for the disposable TASK-026 test EPF only. Never package it."""

import shutil
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
DEST = ROOT / ".local/task026/probe"


def inject(source, key, fragment):
    assert source.count(key) == 1, key
    return source.replace(key, key + "\n" + fragment)


def prepare():
    shutil.copytree(ROOT / "1c/MCPToolkit", DEST)
    path = DEST / "MCPToolkit/Forms/Форма/Ext/Form/Module.bsl"
    source = inject(
        path.read_text(encoding="utf-8"),
        "Процедура ОбработатьКоманду(Команда)",
        r"""
    Проба = КаталогиФайловыхЗаданий.Получить(Команда.id);
    Проба.Вставить("ЗапросПробы", Команда.params.query);
    Метка = Новый ТекстовыйДокумент;
    Метка.УстановитьТекст("1");
    Метка.Записать(Проба.Каталог + "\" + Команда.id + ".entered-" + Строка(Новый УникальныйИдентификатор), КодировкаТекста.UTF8);""",
    )
    source = inject(
        source,
        "Данные = ПолучитьДвоичныеДанныеИзСтроки(ЗаписатьJSON2(Тело), КодировкаТекста.UTF8);",
        r"""
            Если СтрНайти(Задание.ЗапросПробы, "ЗакрытьПоток") > 0 Тогда
                БлокировкаФайловогоИсполнителя.Закрыть();
            ИначеЕсли СтрНайти(Задание.ЗапросПробы, "Переполнение") > 0 Тогда
                Данные = ПолучитьДвоичныеДанныеИзБуфераДвоичныхДанных(Новый БуферДвоичныхДанных(33554433));
                Метка = Новый ТекстовыйДокумент;
                Метка.УстановитьТекст(Строка(Данные.Размер()));
                Метка.Записать(Задание.Каталог + "\" + Задание.Ид + ".oversize", КодировкаТекста.UTF8);
            КонецЕсли;""",
    )
    path.write_text(source, encoding="utf-8")
    print(DEST / "MCPToolkit.xml")


if __name__ == "__main__":
    prepare()
