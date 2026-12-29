"""Local-only, disposable TASK-091 experiment. No proxy, channels or MCP commands."""

import argparse
import hashlib
import json
import math
import os
from pathlib import Path
import re
import shutil
import statistics
import subprocess
import tempfile
import time

import win32process


HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
LOCAL = ROOT / ".local"
SOURCE = ROOT / "1c/MCPToolkit"
FIXTURE = LOCAL / "core-check/db83/1Cv8.1CD"
FIXTURE_HASH = "45b004dfb50c7f4c9ffcaa6d8ffab48d6230ca5fe26decf8564fc64625adb01a"
BIN = Path(r"C:\Program Files\1cv8\8.3.27.2342\bin")
USER = "MVPTester"
QUIET = ["/DisableStartupDialogs", "/DisableStartupMessages"]
HIDDEN = subprocess.STARTUPINFO()
HIDDEN.dwFlags |= subprocess.STARTF_USESHOWWINDOW
HIDDEN.wShowWindow = subprocess.SW_HIDE


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def prepare(work):
    if not FIXTURE.is_file() or sha(FIXTURE) != FIXTURE_HASH:
        raise ValueError("Expected the original db83 stand, see go-proxy/channel_stand.py")
    for key in ("qa1", "qa2"):
        dest = work / key / "1Cv8.1CD"
        dest.parent.mkdir()
        shutil.copyfile(FIXTURE, dest)
        if sha(dest) != FIXTURE_HASH:
            raise ValueError("Copy differs from fixture")
    result = subprocess.run(["pwsh", "-NoProfile", "-File", ROOT / "go-proxy/channel_preflight.ps1",
                             "-Stand", work], check=True, timeout=90, capture_output=True)
    if result.stdout.decode("utf-8-sig").split() != ["qa1", USER, "False", "qa2", USER, "False"]:
        raise ValueError("Invalid preflight response")
    print("Both copies verified, MVPTester warning off", flush=True)


def replace(text, old, new):
    if text.count(old) != 1:
        raise ValueError("Probe location changed: " + old[:50])
    return text.replace(old, new)


def instrument(text, work, count, runs):
    # Remove the normal connection entry points from the temporary form.
    for name, code in (
        ("ПриСозданииНаСервере", "СледитьЗаКомандами = Истина;\n\tНастроитьЦветаЖурнала();"),
        ("ПриОткрытии", "Если " + " Или ".join(f'ПараметрЗапуска = "{key}"' for key in runs) +
         ' Тогда\n\t\tСтарт091();\n\tИначе\n\t\tОтказ = Истина;\n\tКонецЕсли;'),
        ("ПередЗакрытиемПараллельности", ""),
        ("ПриЗакрытии", ""),
    ):
        pattern = rf"(?ms)^(Процедура {name}\([^)]*\))\s*.*?^КонецПроцедуры"
        text, hits = re.subn(pattern, lambda m: m[1] + "\n\t" + code + "\nКонецПроцедуры", text)
        if hits != 1:
            raise ValueError(name)
    text = replace(text, "Данные.Ответ = ТекстДляЖурнала(Ответ);",
                   "Данные.Ответ = Подробности091(Ответ);\n\tНачалоИтога091 = ТекущаяУниверсальнаяДатаВМиллисекундах();")
    # C uses the production summary. A serializes data as JSON, B has a test-only budget.
    summary = "Итог = КраткийИтогДанныхЖурнала(ЗначениеИтога);"
    text = replace(text, summary, f"""Если Замер091.НовыйИтог Тогда
            {summary}
        ИначеЕсли Замер091.Лимит И ТипЗнч(Разбор) = Тип("Структура") И Разбор.Свойство("data") Тогда
            Итог = ?(Данные.Ответ = Замер091.Метка, Замер091.Метка, "Данные");
        Иначе
            Итог = ТекстДляЖурнала(ЗначениеИтога);
        КонецЕсли;""")
    status = 'Запись.Статус = ?(ЕстьОшибка, "Ошибка", "Выполнено");'
    text = replace(text, status, 'Замер091.Строка.Вставить("summary", ТекущаяУниверсальнаяДатаВМиллисекундах() - НачалоИтога091);\n\t' + status)
    probe = (HERE / "probe.bsl").read_text(encoding="utf-8-sig")
    probe = probe.replace("@PREVIEW@", "Истина" if any(k.startswith("C") for k in runs) else "Ложь")
    return ("&НаКлиенте\nПерем Замер091;\n" + text + "\n" +
            probe.replace("@WORK@", str(work)).replace("@COUNT@", str(count)))


def build(work, count, runs, env):
    src = work / "src"
    shutil.copytree(SOURCE, src)
    module = src / "MCPToolkit/Forms/Форма/Ext/Form/Module.bsl"
    original = sha(module)
    text = instrument(module.read_text(encoding="utf-8-sig"), work, count, runs)
    module.write_text(text, encoding="utf-8-sig")
    subprocess.run([BIN / "1cv8.exe", "DESIGNER", "/F", work / "qa1", "/N", USER, *QUIET,
                    "/LoadExternalDataProcessorOrReportFromFiles", src / "MCPToolkit.xml",
                    work / "probe.epf", "/Out", work / "build.log"], cwd=work,
                   env=env, check=True, startupinfo=HIDDEN, timeout=90)
    print("Source module SHA256", original, flush=True)


def measure(work, key, count, env):
    # Query only the process created by this invocation. No global enumeration or shutdown.
    cmd = [BIN / "1cv8c.exe", "ENTERPRISE", "/F", work / "qa2", "/N", USER, *QUIET,
           "/Execute", work / "probe.epf", "/C", key, "/Out", work / (key + ".log")]
    peak = idle = warm = None
    end = time.monotonic() + 130
    with subprocess.Popen(cmd, cwd=work, env=env, startupinfo=HIDDEN) as child:
        try:
            while child.poll() is None:
                if time.monotonic() > end:
                    raise TimeoutError(key)
                if (work / (key + ".err")).exists():
                    raise ValueError(f"Probe failed, inspect {key}.err")
                if (work / (key + ".warm")).exists() and not (work / (key + ".sampled")).exists():
                    stats = win32process.GetProcessMemoryInfo(child._handle)
                    warm = warm or stats["WorkingSetSize"]
                    peak = stats["PeakWorkingSetSize"]
                    if (work / (key + ".idle")).exists():
                        idle = stats["WorkingSetSize"]
                time.sleep(0.025)
            if child.returncode or not all((peak, warm, idle)):
                raise RuntimeError(f"{key} failed, code {child.returncode}")
        finally:
            if child.poll() is None:
                child.terminate()
                child.wait(timeout=10)
    rows = json.loads((work / (key + ".json")).read_text(encoding="utf-8-sig"))
    if [r["profile"] for r in rows] != [p for p in range(3) for _ in range(count)]:
        raise ValueError("Unexpected samples")
    remaining = 524288
    for row in rows:
        limited = key[0] == "B" and row["bytes"] > remaining
        if limited != row["limited"]:
            raise ValueError("Budget mismatch")
        if not limited:
            remaining -= row["bytes"]
    metrics = dict(warm=warm, peak=peak, idle=idle)
    print(key, {k: round(v / 2**20, 1) for k, v in metrics.items()}, flush=True)
    return dict(key=key, **metrics, rows=rows)


def summarize(data):
    for opened in "01":
        for variant in "ABC":
            series = [r for r in data if r["key"].startswith(variant + opened)]
            if not series:
                continue
            for p in range(3):
                values = [r for s in series for r in s["rows"] if r["profile"] == p]
                metrics = []
                for name in ("summary", "finish", "response"):
                    numbers = sorted(r[name] for r in values)
                    metrics += [statistics.median(numbers), numbers[math.ceil(.95 * len(numbers)) - 1]]
                print(variant + opened, p, "summary/finish/response median,p95", metrics)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--smoke", action="store_true", help="One call per profile and variant")
    parser.add_argument("--preview", action="store_true", help="Compare A (JSON) vs C (current summary) with full details")
    parser.add_argument("--repeat-pair", action="store_true", help="Repeat only the first full A/C pair")
    args = parser.parse_args()
    if args.repeat_pair and (not args.preview or args.smoke):
        parser.error("--repeat-pair requires --preview without --smoke")
    count = 1 if args.smoke else 20
    runs = ["A11", "B11"] if args.smoke else [
        mode + str(n) for n in (1, 2, 3)
        for mode in (("A0", "B0", "A1", "B1") if n % 2 else ("B1", "A1", "B0", "A0"))
    ]
    if args.preview:
        runs = ["A01", "C01", "A11", "C11"] if args.smoke else ["A01", "C01", "C02", "A02", "A03", "C03"]
        if args.repeat_pair:
            runs = runs[:2]
    if LOCAL.resolve() != LOCAL or FIXTURE.resolve() != FIXTURE:
        raise ValueError("Local workspace and fixture required")
    work = Path(tempfile.mkdtemp(prefix="journal-091-", dir=LOCAL))
    print(work, flush=True)
    prepare(work)
    env = dict(os.environ, LOCALAPPDATA=str(work))
    build(work, count, runs, env)
    data = []
    for run in runs:
        data.append(measure(work, run, count, env))
        (work / "results.json").write_text(json.dumps(data, indent=2), encoding="utf-8")
    summarize(data)


if __name__ == "__main__":
    main()
