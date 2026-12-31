"""Windows / 1C 8.3.27. Exercise the real Toolkit editors on a disposable db83 stand."""
import argparse
import asyncio
import ctypes
from ctypes import wintypes as win
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import time

import win32gui
import win32process

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "form_journal"))
import stand  # preflight and the pinned db83 fixture

sys.path.insert(0, str(stand.ROOT / "go-proxy"))


class ThreadInfo(ctypes.Structure):
    _fields_ = ([("size", win.DWORD), ("flags", win.DWORD)] +
                [(key, win.HWND) for key in ("active", "focus", "capture", "menu", "move", "caret")] +
                [("rect", win.RECT)])


def focused_window(pid):
    threads = []

    def collect(hwnd, _):
        thread, owner = win32process.GetWindowThreadProcessId(hwnd)
        if owner == pid:
            threads.append(thread)

    win32gui.EnumWindows(collect, None)
    for thread in threads:
        info = ThreadInfo()
        info.size = ctypes.sizeof(info)
        if ctypes.windll.user32.GetGUIThreadInfo(thread, ctypes.byref(info)) and info.focus:
            if win32process.GetWindowThreadProcessId(info.focus)[1] == pid:
                return info.focus
    raise RuntimeError("No focus in the test client")


def build(work, env):
    src = work / "src"
    shutil.copytree(stand.SOURCE, src)
    module = src / "MCPToolkit/Forms/Форма/Ext/Form/Module.bsl"
    text = module.read_text(encoding="utf-8-sig")
    timer = 'ПодключитьОбработчикОжидания("КонтрольСервернойЧасти", 5, Ложь);'
    text = stand.replace(text, timer, timer + '\n\tПодключитьОбработчикОжидания("Ввод116", 0.3, Истина);\n\tВозврат;')
    # Stop at the actual transport parameters. Only fp may use the local file proxy.
    point = 'УстановитьСтатус("Подключение к прокси...", Ложь, Истина);'
    text = stand.replace(text, point, """Сверить116(ПодключениеКанала.Канал, ПодключениеКанала.Адрес);
    Если ПараметрЗапуска <> "fp" Или ПодключениеКанала.Адрес <> "file://@WORK@\\новый путь" Тогда
        ФлагПодключения = Ложь;
        ПодключениеКанала = Неопределено;
        ЗавершитьРаботуСистемы(Ложь);
        Возврат;
    КонецЕсли;
    """ + point)
    probe = (HERE / "probe.bsl").read_text(encoding="utf-8-sig")
    module.write_text((text + "\n" + probe).replace("@WORK@", str(work)), encoding="utf-8-sig")
    subprocess.run([stand.BIN / "1cv8.exe", "DESIGNER", "/F", work / "qa1", "/N", stand.USER,
                    *stand.QUIET, "/LoadExternalDataProcessorOrReportFromFiles", src / "MCPToolkit.xml",
                    work / "input.epf", "/Out", work / "build.log"], cwd=work, env=env, check=True,
                   timeout=90, startupinfo=stand.HIDDEN)


def exercise(work, env, key, endpoint):
    cmd = [stand.BIN / "1cv8c.exe", "ENTERPRISE", "/F", work / "qa2", "/N", stand.USER,
           *stand.QUIET, "/Execute", work / "input.epf", "/C", key, "/Out", work / (key + ".log")]

    def wait(stage):
        deadline = time.monotonic() + 35
        while not (work / (key + "." + stage)).is_file():
            if child.poll() is not None or time.monotonic() > deadline or list(work.glob(key + ".*_error")):
                raise RuntimeError(f"{key}: {stage} not confirmed")
            time.sleep(.06)

    def post(msg, code, flags=1):
        if child.poll() is not None or win32process.GetWindowThreadProcessId(hwnd)[1] != child.pid:
            raise RuntimeError("Test window changed")
        win32gui.PostMessage(hwnd, msg, code, flags)

    with subprocess.Popen(cmd, cwd=work, env=env, startupinfo=stand.HIDDEN) as child:
        try:
            if not key.endswith("x"):
                wait("focus")
                hwnd = focused_window(child.pid)
                target = "file://" + str(work / "новый путь") if key.startswith("f") else "dev116-main"
                if key == "ce":
                    target = "ошибка!"
                # Leave the penultimate character out. Insert it at the same caret after refresh.
                for char in (target[:-2] + target[-1] if key.endswith("p") else target):
                    post(0x102, ord(char))  # WM_CHAR, no clipboard or foreground window
                time.sleep(.35)
                if key.endswith(("p", "t")):
                    vk = 37 if key.endswith("p") else 9  # Left or Tab
                    post(0x100, vk)
                    post(0x101, vk, 0xC0000001)
                    time.sleep(.25)
                (work / (key + ".typed")).touch()
                wait("refreshed")
                if key.endswith("p"):
                    time.sleep(.2)
                    post(0x102, ord(target[-2]))
            wait("ok")
            if key == "fp":
                from channel_stand import verify_form
                asyncio.run(verify_form(child, endpoint, "dev116-main-old", "file"))
                if (work / "старый").exists() or (work / "устаревший").exists():
                    raise RuntimeError("Unexpected exchange directory")

                def close(hwnd, _):
                    if (win32process.GetWindowThreadProcessId(hwnd)[1] == child.pid
                            and win32gui.GetClassName(hwnd).startswith("V8TopLevelFrame")):
                        win32gui.PostMessage(hwnd, 0x10, 0, 0)

                win32gui.EnumWindows(close, None)
            child.wait(timeout=25)
            print(key, "OK", flush=True)
        finally:
            if child.poll() is None:
                child.terminate()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("proxy", type=Path, help="Standard toolkit-proxy.exe built from this checkout")
    args = parser.parse_args()
    work = Path(tempfile.mkdtemp(prefix="channel-input-", dir=stand.LOCAL))
    print(work, flush=True)
    stand.prepare(work)
    env = dict(os.environ, LOCALAPPDATA=str(work))
    env.pop("OPERATION_JOURNAL_DIR", None)
    build(work, env)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    cfg = work / "config.json"
    cfg.write_text(json.dumps(dict(port=port, channels=["dev116-main-old"], auto_register=True,
                                   rdp_dvc=False, monitor=dict(enabled=False))), encoding="utf-8")
    with subprocess.Popen([args.proxy.resolve(), "-config", cfg, "-exchange", work / "новый путь",
                           "-journal-copy", work / "journal/operations.sqlite3"], env=env, cwd=work,
                          creationflags=subprocess.CREATE_NO_WINDOW) as proxy:
        try:
            for case in ("cp", "ct", "fp", "ft", "ce"):
                for key in (case, case + "x"):
                    if proxy.poll() is not None:
                        raise RuntimeError("Stand proxy exited")
                    exercise(work, env, key, f"http://127.0.0.1:{port}/mcp")
        finally:
            if proxy.poll() is None:
                proxy.terminate()


if __name__ == "__main__":
    main()
