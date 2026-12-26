"""Статические проверки основной формы. Фактическое закрытие окна проверяется в 1С."""
from pathlib import Path
import re
import unittest


ROOT = Path(__file__).resolve().parents[1]
FORM = (ROOT / "1c/MCPToolkit/MCPToolkit/Forms/Форма/Ext/Form/Module.bsl").read_text(encoding="utf-8-sig")


def method(name):
    body, = re.findall(
        rf"^(?:Процедура|Функция) {name}\((.*?)^Конец(?:Процедуры|Функции)$", FORM, re.M | re.S
    )
    return re.sub(r"(?m)^\s*//.*$", "", body)


class DvcStalePromptTests(unittest.TestCase):
    def ordered(self, body, *parts):
        start = 0
        for part in parts:
            pos = body.find(part, start)
            self.assertNotEqual(pos, -1, part)
            start = pos + len(part)

    def test_only_dvc_registers_a_question_before_the_window_can_close(self):
        self.ordered(method("ОбработатьКоманду"),
                     'Если Маршрут.Адрес = "dvc://" Тогда',
                     'Вставить("ПопыткаDVC", Маршрут.ПопыткаИд)', "ОткрытьПодтверждениеОпаснойКоманды(")
        self.ordered(method("ОткрытьПодтверждениеОпаснойКоманды"),
                     'Свойство("ПопыткаDVC")', 'Маршрут.Вставить("ИдПодтвержденияDVC", Команда._toolkit_approval.id)',
                     'Сеанс.Вставить("ВопросDVC", ВопросDVC)', "Если Не ПроверитьВопросDVC(Сеанс)",
                     "ФормаРазрешения = ОткрытьФорму(", "Сеанс.ВопросDVC.ИдПодтверждения = ВопросDVC.ИдПодтверждения",
                     "ВопросDVC.Окно = ФормаРазрешения", "ПроверитьВопросDVC(Сеанс)")

    def test_reset_expiry_and_duplicate_checked_before_dispatch(self):
        self.ordered(method("ОбработатьСобытиеDVC"), "КомпонентаDVC.NextDvc()",
                     'ПроверитьВопросDVC(ПодключениеКанала, СобытиеDVC = ":permissions_reset")',
                     'КодDVC = "permissions_reset"', "ЗавершитьСеансРазрешений()",
                     "Не ВопросАктуален Или ПодключениеКанала.ВопросDVC.Команда.id <> Задание.id",
                     "ОбработатьКоманду(Задание)")
        self.ordered(method("ЗакончитьПодключениеКанала"), 'Если Сеанс.Адрес = "dvc://" Тогда',
                     "ПроверитьВопросDVC(Сеанс, Истина)", "КомпонентаDVC.StopDvc()")

    def test_stale_cleanup_cannot_send_another_reply_or_remove_a_new_route(self):
        body = method("ПроверитьВопросDVC")
        self.ordered(body, 'Маршрут.Адрес = "dvc://"', "Маршрут.ПопыткаИд = Сеанс.ПопыткаИд",
                     "Маршрут.ИдПодтвержденияDVC = Вопрос.ИдПодтверждения",
                     'АктуальнаяДоставкаКоннектора(Маршрут, Ид, "current")', "Возврат Истина",
                     'Сеанс.Удалить("ВопросDVC")', "Если СвойМаршрут Тогда",
                     "МаршрутыОтветовПрокси.Удалить(Ид)", '"approval_stale"',
                     'ЗавершитьЗаписьЖурнала("proxy:" + Строка(Ид)', "Вопрос.Окно.Закрыть(Ложь)")
        self.assertNotRegex(body, "ReplyDvc|ОтправитьРезультатНаСервер|ПринятьРешениеПоОпаснойКоманде")

    def test_late_callback_and_session_grant_require_the_live_question_and_atomic_start(self):
        self.ordered(method("ОбработатьРезультатПодтверждения"),
                     "ДополнительныеПараметры.ПопыткаDVC <> Сеанс.ПопыткаИд",
                     "Сеанс.ВопросDVC.ИдПодтверждения <> ДополнительныеПараметры.ИдПодтверждения",
                     "Если Не ПроверитьВопросDVC(Сеанс) Тогда Возврат", 'Сеанс.Удалить("ВопросDVC")',
                     'Маршрут.Адрес = "dvc://" И Разрешено = "session_allow"',
                     "Если РазрешитьСеансDVC Тогда Разрешено = Истина", "ПринятьРешениеПоОпаснойКоманде(",
                     "ВыполнитьПринятуюКоманду(Команда, РазрешитьСеансDVC)")
        self.ordered(method("ВыполнитьПринятуюКоманду"), '"running"',
                     "Если Не АктуальнаяДоставкаКоннектора(Маршрут, Команда.id, Этап)", "Возврат;",
                     'Если РазрешитьСеансDVC И Маршрут.Адрес = "dvc://"',
                     'РежимПодтвержденияОпасныхОпераций = "session_allow"', "ВыполнитьКомандуСУчетомКонтекста(")
