"""Windows-only lab probe for the physical identity of a disposable 1Cv8.1CD.

Run on the disk owner. A new request must appear next to the actual file.
Never accept a path or a database ID from the requester. This tests ordinary
copies, not a malicious client able to forward requests between directories.
"""
import argparse
import ctypes
from contextlib import closing
from ctypes import wintypes
import hashlib
from pathlib import Path
import re
import shutil
import socket
import time
import uuid

import win32file

info = ctypes.WinDLL("kernel32", use_last_error=True).GetFileInformationByHandleEx
info.argtypes = [wintypes.HANDLE, ctypes.c_int, ctypes.c_void_p, wintypes.DWORD]
info.restype = wintypes.BOOL


def physical_id(path):
    # No data access. Keep sharing compatible with the running 1C client.
    with closing(win32file.CreateFile(str(path), 0, 7, None, 3, 0, None)) as handle:
        buf = ctypes.create_string_buffer(24)
        if not info(int(handle), 18, buf, len(buf)):  # FileIdInfo
            raise ctypes.WinError(ctypes.get_last_error())
        if not any(buf.raw[8:]):
            raise ValueError("No file identifier")
        scope = socket.gethostname().lower().encode()
        return hashlib.sha256(b"file-v2\0" + scope + b"\0" + buf.raw).hexdigest()


def respond(folder, expected):
    for request in folder.glob("id83-*.ask"):
        if not re.fullmatch(r"id83-[a-fA-F0-9]{32}\.ask", request.name):
            continue
        reply = request.with_suffix(".answer")
        if reply.exists() or request.is_symlink():
            continue
        actual = physical_id(folder / "1Cv8.1CD")
        if actual != expected:
            raise RuntimeError("File changed during test")
        temp = folder / (uuid.uuid4().hex + ".part")
        with temp.open("x", encoding="ascii") as out:
            out.write(actual)
        temp.rename(reply)
        print("Answered fresh challenge", flush=True)


def fixture(source, dest):
    shutil.copytree(source, dest)
    module = dest / "MCPToolkit/Forms/Форма/Ext/Form/Module.bsl"
    s = module.read_text(encoding="utf-8-sig")
    start = s.index("Функция КомпонентыАдресаБазы(АдресИБ)")
    end = s.index("КонецФункции", start)
    # A bounded synchronous wait is restricted to this disposable lab EPF.
    s = s[:start] + r'''Функция КомпонентыАдресаБазы(АдресИБ)
    Если Не ЗначениеЗаполнено(АдресИБ.File) Тогда ВызватьИсключение "Только файловый стенд"; КонецЕсли;
    Каталог = АдресИБ.File;
    Если Прав(Каталог, 1) <> "\" Тогда Каталог = Каталог + "\"; КонецЕсли;
    Метка = Каталог + "id83-" + СтрЗаменить(Строка(Новый УникальныйИдентификатор), "-", "");
    ПолучитьДвоичныеДанныеИзСтроки("?", КодировкаТекста.UTF8, Ложь).Записать(Метка + ".ask");
    ОтветСтенда = Новый Файл(Метка + ".answer");
    Срок = ТекущаяУниверсальнаяДатаВМиллисекундах() + 5000;
    Пока Не ОтветСтенда.Существует() Цикл
        Если ТекущаяУниверсальнаяДатаВМиллисекундах() >= Срок Тогда
            ВызватьИсключение "Нет подтверждения владельца файла";
        КонецЕсли;
    КонецЦикла;
    ЗначениеСтенда = Новый ТекстовыйДокумент;
    ЗначениеСтенда.Прочитать(Метка + ".answer", КодировкаТекста.UTF8);
    Отпечаток = СокрЛП(ЗначениеСтенда.ПолучитьСтроку(1));
    Если СтрДлина(Отпечаток) <> 64 Тогда ВызватьИсключение "Некорректный ответ стенда"; КонецЕсли;
    Поля = Новый Массив;
    Поля.Добавить("file-v2");
    Поля.Добавить(Отпечаток);
    Возврат Поля;
''' + s[end:]
    module.write_text(s, encoding="utf-8-sig")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("folder", type=Path)
    parser.add_argument("--fixture", action="store_true")
    args = parser.parse_args()
    if args.fixture:
        fixture(Path(__file__).resolve().parents[1] / "1c/MCPToolkit", args.folder)
    else:
        base = args.folder.resolve(strict=True)
        identity = physical_id(base / "1Cv8.1CD")
        deadline = time.monotonic() + 3600
        while time.monotonic() < deadline and not (base / "id83.stop").exists():
            respond(base, identity)
            time.sleep(0.05)
