"""Run real approval windows on an isolated 1C copy with fake native events and no proxy."""
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile

from stand import BIN, FIXTURE, HIDDEN, LOCAL, QUIET, SOURCE, USER, prepare, replace, sha


def instrument(source, work):
    for name, code in (
        ("ПриСозданииНаСервере", "СледитьЗаКомандами = Истина;\n\tНастроитьЦветаЖурнала();"),
        ("ПриОткрытии", 'Если ПараметрЗапуска = "stale084" Тогда\n'
         '\t\tПодключитьОбработчикОжидания("НачатьПробу084", 0.2, Истина);\n'
         '\tИначе\n\t\tОтказ = Истина;\n\tКонецЕсли;'),
        ("ПередЗакрытиемПараллельности", ""),
        ("ПриЗакрытии", ""),
    ):
        pattern = rf"(?ms)^(Процедура {name}\([^)]*\))\s*.*?^КонецПроцедуры"
        source, hits = re.subn(pattern, lambda m: m[1] + "\n\t" + code + "\nКонецПроцедуры", source)
        if hits != 1:
            raise ValueError(name)
    source = replace(source, 'СобытиеDVC = КомпонентаDVC.NextDvc();', 'СобытиеDVC = Событие084;')
    source = replace(source, 'Возврат КомпонентаDVC.MarkDvc(Ид, Этап);',
                     'Возврат (Этап = "current" Или Этап = "awaiting_approval") И Актуален084;')
    declarations = "".join("&НаКлиенте\nПерем " + field + "084;\n"
                           for field in ("Показ", "Окно", "Актуален", "Событие"))
    probe = Path(__file__).with_suffix(".bsl").read_text(encoding="utf-8-sig")
    return declarations + source + "\n" + probe.replace("@WORK@", str(work))


def run():
    if LOCAL.resolve() != LOCAL or FIXTURE.resolve() != FIXTURE:
        raise ValueError("Local workspace required")
    work = Path(tempfile.mkdtemp(prefix="approval-084-", dir=LOCAL))
    print(work, flush=True)
    prepare(work)
    env = dict(os.environ, LOCALAPPDATA=str(work))
    src = work / "src"
    shutil.copytree(SOURCE, src)
    module = src / "MCPToolkit/Forms/Форма/Ext/Form/Module.bsl"

    def build(stem):
        epf = work / (stem + ".epf")
        subprocess.run([BIN / "1cv8.exe", "DESIGNER", "/F", work / "qa1", "/N", USER, *QUIET,
                        "/LoadExternalDataProcessorOrReportFromFiles", src / "MCPToolkit.xml",
                        epf, "/Out", work / (stem + "-build.log")], cwd=work, env=env,
                       check=True, startupinfo=HIDDEN, timeout=120)
        print(stem, sha(epf), flush=True)
        return epf

    print("Module", sha(module), flush=True)
    build("MCPToolkit")
    module.write_text(instrument(module.read_text(encoding="utf-8-sig"), work), encoding="utf-8-sig")
    epf = build("probe")
    command = [BIN / "1cv8c.exe", "ENTERPRISE", "/F", work / "qa2", "/N", USER, *QUIET,
               "/Execute", epf, "/C", "stale084", "/Out", work / "client.log"]
    subprocess.run(command, cwd=work, env=env, startupinfo=HIDDEN, timeout=75, check=True)
    result = (work / "result.txt").read_text(encoding="utf-8-sig").strip()
    if result != "closed=2 stale=2 session=ask":
        raise ValueError(result)
    print(result)


if __name__ == "__main__":
    run()
