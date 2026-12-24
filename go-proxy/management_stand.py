"""Isolated TASK-075 smoke test. Use only with preflight-checked qa1/qa2 copies."""
import asyncio
import json
import os
import secrets
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from pathlib import Path

from cryptography.hazmat.primitives.kdf.argon2 import Argon2id
from local_file_stand import CLIENT, ROOT, start_proxy, stop
from verify import call, query

base = ROOT / ".local/task075"
old = ROOT / "build/MCPToolkit__26_D20_U19.epf"
epf, executable = [Path(arg).resolve() for arg in sys.argv[1:]]
work = Path(tempfile.mkdtemp(dir=base))
print("stand", work.name, flush=True)
os.environ["LOCALAPPDATA"] = str(work)
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
url = f"http://127.0.0.1:{port}"
secret = secrets.token_urlsafe()
password_hash = Argon2id(salt=os.urandom(16), length=32, iterations=2, memory_cost=19456, lanes=1).derive_phc_encoded(secret.encode())
cfg = work / "config.json"
cfg.write_text(json.dumps(dict(port=port, channels=["alpha", "unused"], auto_register=True,
    mcp_discovery_channels=["*"], extension_field=9007199254740993,
    monitor=dict(enabled=True, use_password=True, password_hash=password_hash, allow_management=True))))


def wait(check):
    for _ in range(120):
        if check():
            return
        time.sleep(.5)
    raise TimeoutError(check)


def client(channel, key, source, address):
    startup = subprocess.STARTUPINFO()
    startup.dwFlags |= subprocess.STARTF_USESHOWWINDOW
    startup.wShowWindow = subprocess.SW_HIDE
    proc = subprocess.Popen([CLIENT, "ENTERPRISE", "/F", base/key, "/N", "MVPTester", "/Execute", source,
        "/C", f"startup;mode=proxy;url={address};channel={channel}", "/DisableStartupDialogs",
        "/DisableStartupMessages", "/Out", work/(channel+".log")], cwd=work, startupinfo=startup)
    stack.callback(stop, proc)
    return proc


def start(exe):
    proc = start_proxy(work, cfg, exe, False)
    stack.callback(stop, proc)
    time.sleep(2)
    assert proc.poll() is None
    return proc


def invoke(name, tool, **kwargs):
    return asyncio.run(call(url+"/mcp?channel="+name, tool, **kwargs))


def browser(action):
    subprocess.run(["node", Path(__file__).with_name("verify_actions.cjs"), str(port), action],
        env=dict(os.environ, STAND_PASSWORD=secret), check=True, timeout=50)


def check(channel):
    asyncio.run(query(url+"/mcp", channel))
    print(channel, "safe query OK", flush=True)


def login():
    request = urllib.request.Request(url+"/ui/login", secret.encode(), {"Origin":url,"Content-Type":"text/plain"})
    with urllib.request.urlopen(request, timeout=8) as response:
        return json.load(response)["token"]


def get(path):
    with urllib.request.urlopen(urllib.request.Request(url+path, headers={"Authorization":"Bearer "+token}), timeout=6) as response:
        return json.load(response)


def active(channel):
    return any(c["name"]==channel and c.get("session_count") for c in get("/ui/channels")["channels"])


with ExitStack() as stack:
    proxy = start(executable)
    token = login()
    beta = client("beta","qa2",old,url)
    wait(lambda: active("beta"))
    check("beta")
    pool = ThreadPoolExecutor(1)
    pending = pool.submit(invoke,"alpha","execute_query",query="ВЫБРАТЬ 1 КАК Ответ")
    wait(lambda: any((work/"exchange/alpha").glob("*/*.request.json")))
    browser("reset")
    reply = pending.result(12)
    assert reply["started"] is False, reply
    pool.shutdown()
    token = login()
    wait(lambda: any(c["Outcome"]=="cancelled" for c in get("/ui/log?channel=alpha")["calls"]))
    cancelled = next(c["ID"] for c in get("/ui/log?channel=alpha")["calls"] if c["Outcome"]=="cancelled")
    alpha = client("alpha","qa1",epf,"file://"+str(work/"exchange"))
    wait(lambda: active("alpha"))
    check("alpha")
    check("beta")
    for channel in ("alpha","beta"):
        forms = invoke(channel,"get_channel_status")["instances"]
        print(channel, [f.get("epf_version") for f in forms], flush=True)
        assert any(f.get("epf_version") for f in forms)
    browser("delete")
    token = login()
    doc = json.loads(cfg.read_text())
    assert doc["channels"]==["alpha"] and doc["extension_field"]==9007199254740993
    assert "unused" not in str(invoke("beta","list_channels"))
    check("beta")
    check("alpha")
    stop(proxy)
    proxy = start(executable)
    token = login()
    wait(lambda: active("beta") and active("alpha"))
    assert not any(c["name"]=="unused" for c in get("/ui/channels")["channels"])
    check("alpha")
    check("beta")
    print("restart OK",flush=True)
    stop(alpha)
    stop(beta)
    stop(proxy)
    legacy = start(ROOT/"build/toolkit-proxy__26_D20_U19.exe")
    token = login()
    assert any(c["ID"]==cancelled for c in get("/ui/log?channel=alpha")["calls"])
    assert not any((work/"exchange/alpha").glob("*/*.request.json"))
    assert not any(c["name"]=="unused" for c in get("/ui/channels")["channels"])
    beta = client("beta","qa2",old,url)
    wait(lambda: active("beta"))
    check("beta")
    print("rollback OK",flush=True)
