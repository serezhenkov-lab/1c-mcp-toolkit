"""Windows test helper for TestHarnessDesignerArguments. No 1C process is started."""
import importlib.util
import json
import sys
import tempfile
from pathlib import Path
from unittest.mock import patch


class Captured(Exception):
    pass


def main():
    skills, ext, target, version = sys.argv[1:]
    root = Path.cwd()
    if not root.parent.name.startswith("TestHarnessDesignerArguments") or sys.platform != "win32":
        raise SystemExit(2)
    tempfile.tempdir = str(root)

    def isolate(event, args):
        if event in {"subprocess.Popen", "os.system", "os.startfile"}:
            raise RuntimeError("child process blocked")
        if event == "open" and isinstance(args[0], str):
            file = Path(args[0])
            if file.name.lower() == ".v8-project.json" and file.absolute() != root / ".v8-project.json":
                raise RuntimeError("foreign registry blocked")

    sys.addaudithook(isolate)
    skill = "db-dump-cf" if ext == "cfe" else "epf-build"
    script = Path(skills) / skill / "scripts" / (skill + ".py")
    spec = importlib.util.spec_from_file_location("harness", script)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    output = root / ("Fixture." + ext)
    source = root / "Fixture.xml"
    sys.argv = [str(script), *json.load(sys.stdin.buffer), "-OutputFile", str(output)]
    if ext == "cfe":
        sys.argv += ["-Extension", "Fixture"]
        operation = f'/DumpCfg "{output}" -Extension "Fixture"'
    else:
        sys.argv += ["-SourceFile", str(source), "-Checks", "off"]
        operation = f'/LoadExternalDataProcessorOrReportFromFiles "{source}" "{output}"'
    if target == "file":
        connection = f'/F "{root / "File DB"}" /N"Fixture Builder"'
    else:
        connection = '/S "fixture.invalid/sample" /N"Fixture Tester" /P"dummy +%"'
    exe = root / version / "bin" / "1cv8.exe"
    expected = f'"{exe}" DESIGNER {connection} {operation} /Out '
    with patch.object(module, "run_platform_process", side_effect=Captured) as launch:
        try:
            module.main()
        except Captured:
            launch.assert_called_once()
            if not launch.call_args.args[0].startswith(expected):
                raise SystemExit(3)
            return
        except SystemExit as exc:
            raise RuntimeError("Harness exited before launch") from exc
    raise SystemExit(4)


if __name__ == "__main__":
    main()
