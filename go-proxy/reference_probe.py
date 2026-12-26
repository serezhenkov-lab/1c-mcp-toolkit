"""Create disposable object-module test sources for reference_object_stand.ps1.

Synthetic fields and job states are restricted to this copy. Never package it.
"""
from pathlib import Path
import shutil
import sys
import tempfile


def instrument(text):
    def replace(old, new):
        nonlocal text
        if text.count(old) != 1:
            raise ValueError(old)
        text = text.replace(old, new)

    marker = 'МоментНаблюдения = XMLСтрока(ТекущаяУниверсальнаяДата()) + "Z";'
    replace(marker, marker + '''
    Бюджет.Вставить("Проба", ЛимитНаМетуОбъект);
    Бюджет.Вставить("Отменить", Ложь);
    Если Бюджет.Проба = 15 Тогда Бюджет.ОстатокБайт = 273; КонецЕсли;''')
    marker = '// Формирование соответствия scope → коллекция метаданных'
    replace(marker, '''
    Если Бюджет.Проба = 11 Тогда
        Бюджет.КонецСрока = 0;
    Иначе
        Для Индекс = 1 По ?(Бюджет.Проба = 17, 1, 4) Цикл
            Кандидаты.Добавить(Новый Структура(
                "meta_name, field_name, field_kind, tabular_section, has_ref",
                "Справочник.Номенклатура", "Поле" + Строка(Индекс), "attribute",
                "", Истина));
        КонецЦикла;
        Возврат Кандидаты;
    КонецЕсли;
    ''' + marker)
    marker = 'Если Не ПравоДоступа("Чтение", ОбъектПоиска)'
    replace(marker, 'Если ИмяПоля = "Поле3" Или Не ПравоДоступа("Чтение", ОбъектПоиска)')
    marker = 'Запрос = Новый Запрос(ТекстЗапроса);\n\t\tЗапрос.УстановитьПараметр("ЦельПоиска", ЦелеваяСсылка);'
    replace(marker, '''
        ТекстЗапроса = "ВЫБРАТЬ &ЦельПоиска КАК Ссылка";
        Если ИмяПоля = "Поле2" Тогда
            ТекстЗапроса = ТекстЗапроса + " ГДЕ ЛОЖЬ";
        ИначеЕсли ИмяПоля = "Поле4" Тогда
            ТекстЗапроса = "ВЫБРАТЬ (";
        ИначеЕсли Бюджет.Проба = 16 Тогда
            ТекстЗапроса = ТекстЗапроса + " ОБЪЕДИНИТЬ ВСЕ " + ТекстЗапроса;
        КонецЕсли;
        ''' + marker)
    marker = 'Результат = Запрос.Выполнить();\n\t\tВыборка = Результат.Выбрать();\n\t\tСекция.status = "empty";'
    replace(marker, marker.replace('Выборка =', 'Если Бюджет.Проба = 18 Тогда Бюджет.КонецСрока = 0; КонецЕсли;\n\t\tВыборка ='))
    marker = 'Бюджет.ОстатокСтрок = Бюджет.ОстатокСтрок - 1;'
    replace(marker, marker + '''
        Если Бюджет.Проба = 12 Тогда Бюджет.КонецСрока = 0; КонецЕсли;
        Если Бюджет.Проба = 13 Тогда Бюджет.Сеанс = -1; КонецЕсли;
        Если Бюджет.Проба = 14 Тогда
            Бюджет.Фоновое = Истина;
            Бюджет.Отменить = Истина;
        КонецЕсли;''')
    marker = 'Если Задание = Неопределено Тогда\n\t\t\t\tБюджет.Причина = "context_changed";'
    replace(marker, '''
            Если Бюджет.Отменить Тогда
                Задание = Новый Структура("Состояние", СостояниеФоновогоЗадания.Отменено);
            КонецЕсли;
            ''' + marker)
    return text


if __name__ == "__main__":
    root = Path(__file__).resolve().parents[1]
    stand = Path(tempfile.mkdtemp(dir=root / ".local", prefix="reference-probe-"))
    target = shutil.copytree(Path(sys.argv[1]), stand / "src")
    obj = target / "MCPToolkit/Ext/ObjectModule.bsl"
    obj.write_text(instrument(obj.read_text(encoding="utf-8")), encoding="utf-8")
    print(stand)
