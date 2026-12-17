"""Windows baseline only: reproduces a lost response with two isolated synthetic channels (~185 s)."""

import json
import os
import socket
import sqlite3
import subprocess
import tempfile
import time
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path


def verify():
    with (
        tempfile.TemporaryDirectory(prefix="toolkit-incident-") as folder,
        ThreadPoolExecutor(4) as pool,
    ):
        root = Path(folder)
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            port = s.getsockname()[1]
        cfg = root / "config.json"
        cfg.write_text(json.dumps(dict(port=port, channels=["alpha", "beta"])))
        db = root / "journal/operations.sqlite3"
        args = [
            str(Path(__file__).resolve().parents[1] / "build/toolkit-proxy__26_12_7_0834.exe"),
            "-config",
            str(cfg),
            "-journal-copy",
            str(db),
        ]

        def start():
            return subprocess.Popen(
                args,
                cwd=folder,
                stderr=subprocess.PIPE,
                creationflags=subprocess.CREATE_NO_WINDOW,
            )

        def stop(p):
            if p.poll() is None:
                p.terminate()
            p.wait(8)
            print(p.stderr.read().decode(errors="replace")[-500:])
            p.stderr.close()

        def call(path, timeout=2):
            assert p.poll() is None
            try:
                data = (
                    None
                    if "api/" not in path
                    else json.dumps(dict(query="ВЫБРАТЬ 1 КАК Проверка")).encode()
                )
                req = urllib.request.Request(
                    f"http://127.0.0.1:{port}/" + path,
                    data=data,
                    headers={"Content-Type": "application/json"},
                )
                with urllib.request.urlopen(req, timeout=timeout) as r:
                    return json.load(r)
            except TimeoutError:
                return "timeout"

        def wait(fun):
            for i in range(160):
                if p.poll() is not None:
                    raise Exception("failed child")
                v = fun()
                if v:
                    return v
                time.sleep(0.05)
            raise Exception("missing file")

        def session(ch):
            d = root / "exchange" / ch
            ptr = d / "current.json"
            wait(ptr.is_file)
            return d / json.loads(ptr.read_text())["session"]

        def claim(d):
            f = wait(lambda: next(d.glob("*.request.json"), None))
            j = json.loads(f.read_text())
            k = j["id"]
            os.rename(f, d / (k + ".running"))
            t = d / (k + ".tmp")
            t.write_text(
                json.dumps(dict(version=1, channel=d.parent.name, session=d.name, id=k))
            )
            t.rename(d / (k + ".fence.json"))
            print("claim", d.parent.name, j["tool"], j["expires_at"])
            return k

        def reply(d, k):
            t = d / (k + ".tmp")
            t.write_text(json.dumps(dict(id=k, success=True, result=1)))
            t.rename(d / (k + ".response.json"))

        p = start()
        try:
            a, b = session("alpha"), session("beta")
            send = "api/execute_query?channel="
            status = "1c/status?channel=alpha"
            first = pool.submit(call, send + "alpha", 1)
            key = claim(a)
            assert (
                first.result() == "timeout"
                and call(status)["awaiting_result_count"] == 1
            )
            sec = pool.submit(call, send + "alpha", 1.5)
            other = pool.submit(call, send + "beta", 4)
            k = claim(b)
            reply(b, k)
            assert (
                other.result() == dict(success=True, result=1)
                and sec.result() == "timeout"
            )
            print("isolated beta OK")
            with sqlite3.connect("file:" + db.as_posix() + "?mode=ro", uri=True) as con:
                assert con.execute("select count(*) from operations").fetchone() == (0,)
            con.close()
            print("start wait for real deadline", flush=True)
            end = time.monotonic() + 181
            while time.monotonic() < end:
                assert not list(a.glob("*.request.json"))
                time.sleep(0.1)
            assert (
                call(status)["awaiting_result_count"] == 1
                and call("health")["file_channel"] == "ready"
            )
            print("after expiry", call(status), call("health"))
            assert call(send + "alpha", 1) == "timeout" and not list(
                a.glob("*.request.json")
            )
            assert [x.name for x in a.glob("*.running")] == [key + ".running"]
            stop(p)
            p = start()
            wait(lambda: session("beta") != b)
            time.sleep(1.3)
            assert call("health")["file_channel"] == "blocked" and session("alpha") == a
            print("PASS: reproduced stalled channel on 26.12.7.0834")
        finally:
            stop(p)


if __name__ == "__main__":
    if not __debug__:
        raise RuntimeError("Assertions required")
    verify()
