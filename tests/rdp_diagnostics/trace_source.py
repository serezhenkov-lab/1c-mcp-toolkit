"""Build input for TASK-059. Only the disposable EPF gets timing calls."""
import hashlib
from pathlib import Path
import shutil
import sys

root = Path(__file__).resolve().parents[2]
out = Path(sys.argv[1])
shutil.copytree(root / "1c/MCPToolkit", out)
form = out / "MCPToolkit/Forms/Форма/Ext/Form/Module.bsl"
source = form.read_text(encoding="utf-8-sig")
# Pin every line anchor to the reviewed form, independent of CRLF/BOM.
digest = hashlib.sha256(source.encode()).hexdigest()
offsets = {
    "ddeac60cdc54e7db3f4a9f0adf8614cd809b7cce1d41faccf7731485843fcf12": 0,
    "768474e210f9ccedeeec00e9dbeb34ca5e2061cb5c2400f8b79cf00c00aa9611": 17,
    "e39f2e883712256874643b4e7c0a0583932eedf1feb655f4d85c7fe48ff4a7b6": 24,
}
if digest not in offsets:
    raise ValueError("Review timing boundaries for the new EPF")

after = {
    1433: "poll", 3041: "receive", 3048: "previous", 3051: "registration",
    3078: "lock", 3080: "lock_size", 2789: "current", 2795: "session",
    3086: "search", 3090: "request_size", 3092: "request", 3098: "recheck",
    3102: "running", 3115: "fence_prepare", 3116: "fence_write", 3117: "fence_move",
    3131: "receive_error", 3134: "received", 1471: "presence_start", 1472: "presence_end",
    2705: "probe_stat", 2706: "probe_read", 2707: "probe_current", 2722: "presence_prepare",
    2723: "presence_write", 2724: "presence_move", 2726: "presence_error",
    3236: "send", 3265: "serialized", 3167: "delivery", 3172: "hash",
    3175: "ack_absent", 3179: "running_check", 3180: "fence_read", 3193: "write_start",
    3194: "response_write", 3197: "response_check", 3198: "response_move",
    3218: "delivery_error", 3228: "confirmed",
}
for n in (2062, 2124, 2169):
    after[n-1], after[n] = "execute_start", "execute_end"

lines = source.splitlines()
lines[41] += "\n&НаКлиенте\nПерем ТрассаСтенда;"
for n, label in after.items():
    arg = {3092: ", Идентификатор", 3167: ", Задание.Ид", 3228: ", Задание.Ид"}.get(n, "")
    index = n - 1 + (offsets[digest] if n >= 2690 else 0)
    if offsets[digest] == 24 and 2690 <= n <= 2724:
        index -= 4 if n < 2722 else 1
    lines[index] += f'\n\tМеткаСтенда059("{label}"{arg});'

lines.append(r'''
&НаКлиенте
Процедура МеткаСтенда059(Этап, Ид = "")
    Момент = ТекущаяУниверсальнаяДатаВМиллисекундах();
    Если ТрассаСтенда = Неопределено Тогда
        ТрассаСтенда = Новый Структура("rows,total", Новый Массив, 0);
    КонецЕсли;
    Если ТрассаСтенда.rows.Количество() < 50000 Тогда
        ТрассаСтенда.rows.Добавить(Новый Структура("ms,stage,id", Момент, Этап, Ид));
    КонецЕсли;
    Если Этап = "confirmed" Тогда
        ТрассаСтенда.total = ТрассаСтенда.total + 1;
        Если ТрассаСтенда.total = 41 Тогда
            Попытка
                Путь = КаталогВременныхФайлов() + "Toolkit059-" + Строка(Новый УникальныйИдентификатор);
                Док = Новый ТекстовыйДокумент;
                Док.УстановитьТекст(ЗаписатьJSON2(ТрассаСтенда));
                Док.Записать(Путь + ".tmp", КодировкаТекста.UTF8);
                ПереместитьФайл(Путь + ".tmp", Путь + ".json");
            Исключение
                ДобавитьВЛог("Ошибка выгрузки замеров TASK-059");
            КонецПопытки;
        КонецЕсли;
    КонецЕсли;
КонецПроцедуры
''')
form.write_text("\n".join(lines), encoding="utf-8-sig")
