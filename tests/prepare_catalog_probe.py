"""Build an isolated source tree for AC-07 without touching product files."""
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
from test_catalog_generation import add_probe


def prepare():
    local = ROOT / '.local'
    local.mkdir(exist_ok=True)
    target = Path(tempfile.mkdtemp(dir=local, prefix='catalog-probe-'))
    for folder in ('1c/MCPToolkit', '1c/runtime', 'go-proxy/monitor'):
        shutil.copytree(ROOT / folder, target / folder, ignore=shutil.ignore_patterns('__pycache__'))
    for pattern in ('onec_mcp_toolkit_proxy/*.py', 'onec_mcp_toolkit_proxy/catalog.json',
                    'go-proxy/*.go', 'go-proxy/go.mod', 'go-proxy/go.sum', 'go-proxy/catalog.json',
                    'tests/test_catalog_proxy.py'):
        for source in ROOT.glob(pattern):
            output = target / source.relative_to(ROOT)
            output.parent.mkdir(exist_ok=True, parents=True)
            shutil.copyfile(source, output)
    command = [sys.executable, '-B', '1c/runtime/generate.py']
    subprocess.run([*command, '--check'], cwd=target, check=True)
    add_probe(target / 'onec_mcp_toolkit_proxy/catalog.json', target / '1c/runtime')
    subprocess.run(command, cwd=target, check=True)
    subprocess.run([*command, '--check'], cwd=target, check=True)
    return target


if __name__ == '__main__':
    print(prepare())
