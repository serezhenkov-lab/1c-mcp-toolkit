"""Race two claims against a withdrawal on a local Windows filesystem."""

import os
import tempfile
import threading
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import pywintypes
import win32file


def verify(roles, guarded):
    if os.name != "nt":
        raise RuntimeError("Windows rename semantics required")
    with tempfile.TemporaryDirectory() as tmp, ThreadPoolExecutor(3) as pool:
        wins = Counter()
        for i in range(300):
            src = Path(tmp) / f"{i}.request.json"
            src.write_bytes(b"test")
            barrier = threading.Barrier(len(roles), timeout=5)

            def move(role):
                dst = (
                    Path(tmp)
                    / f"{i}.{'withdrawn' if role == 'withdraw' else 'running'}"
                )
                barrier.wait()
                handle = None
                if guarded:
                    try:
                        handle = win32file.CreateFile(
                            str(Path(tmp) / "executor.lock"),
                            0xC0000000,
                            1,
                            None,
                            4,
                            0,
                            None,
                        )
                    except pywintypes.error as exc:
                        if exc.winerror == 32:
                            return None
                        raise
                try:
                    os.rename(src, dst)
                except (FileNotFoundError, FileExistsError):
                    return None
                finally:
                    if handle is not None:
                        handle.Close()
                return role

            results = list(pool.map(move, roles))
            winners = [r for r in results if r]
            files = list(Path(tmp).glob(f"{i}.*"))
            if (
                not winners
                or src.exists()
                or len(files) != 1
                or files[0].read_bytes() != b"test"
            ):
                raise RuntimeError((i, results, files))
            if guarded and len(winners) != 1:
                raise RuntimeError(("guarded double success", i, results))
            wins[("+".join(winners), files[0].suffix)] += 1
        print(roles, guarded, dict(wins))


if __name__ == "__main__":
    for roles in (["A", "B"], ["A", "withdraw"], ["A", "B", "withdraw"]):
        for guarded in (False, True):
            verify(roles, guarded)
