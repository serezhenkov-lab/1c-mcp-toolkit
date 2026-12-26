"""Offline preflight for the dedicated Windows stand. Never starts the old EXE."""

import argparse
import json
import msvcrt
import sqlite3
import uuid
from contextlib import ExitStack, closing
from pathlib import Path


def check(work):
    def require(ok, message):
        if not ok:
            raise ValueError(message)

    def regular(path):
        require(
            path.is_file() and not path.is_symlink() and path.stat().st_nlink == 1,
            "invalid file",
        )
        return path

    def read(path):
        return json.loads(regular(path).read_text("utf-8-sig"))

    require(
        work.is_dir() and not work.is_symlink() and not work.is_junction(),
        "invalid root",
    )
    journal = work / "journal"
    exchange = work / "exchange"
    with ExitStack() as stack:

        def lock(folder):
            f = stack.enter_context(regular(folder / "proxy.lock").open("r+b"))
            msvcrt.locking(f.fileno(), msvcrt.LK_NBLCK, 1)

        for folder in (journal, exchange):
            require(
                folder.is_dir()
                and not folder.is_symlink()
                and not folder.is_junction(),
                "invalid layout",
            )
        lock(journal)
        require(
            {p.name for p in journal.iterdir()} == {"operations.sqlite3", "proxy.lock"},
            "journal sidecars",
        )
        db = journal / "operations.sqlite3"
        regular(db)
        with closing(
            sqlite3.connect(db.absolute().as_uri() + "?mode=ro", uri=True)
        ) as con:
            require(
                con.execute("PRAGMA integrity_check").fetchall() == [("ok",)],
                "journal damaged",
            )
            for table, unsafe, reason in [
                (
                    "operations",
                    "state NOT IN ('succeeded','failed','rejected','result_expired')",
                    "unresolved operation",
                ),
                (
                    "file_dispatch",
                    "state NOT IN ('finished','cancelled') OR cleaned<>1",
                    "unresolved dispatch",
                ),
                ("file_channel", "target<>''", "unfinished rotation"),
            ]:
                require(
                    not con.execute(
                        f"SELECT 1 FROM {table} WHERE {unsafe} LIMIT 1"
                    ).fetchone(),
                    reason,
                )
            check_receipt_compatibility(con)
            sessions = dict(con.execute("SELECT channel,session FROM file_channel"))
            require(
                sessions
                and set(sessions)
                == set(read(work / "config.json")["channels"])
                == {p.name for p in exchange.iterdir()},
                "channel mismatch",
            )
            for table in ("operations", "file_dispatch"):
                require(
                    not con.execute(
                        f"SELECT 1 FROM {table} WHERE channel NOT IN (SELECT channel FROM file_channel) LIMIT 1"
                    ).fetchone(),
                    "orphan channel",
                )
            for channel in exchange.iterdir():
                require(
                    channel.is_dir()
                    and not channel.is_junction()
                    and not channel.is_symlink(),
                    "invalid channel",
                )
                lock(channel)
                sid = sessions[channel.name]
                require(
                    str(uuid.UUID(sid)) == sid
                    and read(channel / "current.json")["session"] == sid,
                    "session mismatch",
                )
                require(
                    read(channel / "current.json")
                    == {"channel": channel.name, "version": 1, "session": sid},
                    "wrong pointer",
                )
                require(
                    not (channel / sid).is_junction()
                    and not (channel / sid).is_symlink(),
                    "invalid session",
                )
                require(
                    read(channel / sid / "session.json")
                    == {"channel": channel.name, "version": 1, "file_ack_version": 1},
                    "unknown session format",
                )
                for path in channel.iterdir():
                    require(
                        not path.is_symlink() and not path.is_junction(),
                        "link in exchange",
                    )
                    if path.is_dir():
                        require(
                            str(uuid.UUID(path.name)) == path.name,
                            "unexpected directory",
                        )
                        for item in path.iterdir():
                            require(
                                item.is_file()
                                and not item.is_symlink()
                                and item.name
                                == (
                                    "session.json"
                                    if path.name == sid
                                    else "retired-current.json"
                                ),
                                "pending exchange file",
                            )
                    else:
                        require(
                            path.name
                            in ("executor.lock", "proxy.lock", "current.json"),
                            "unexpected file",
                        )


def check_receipt_compatibility(con):
    """Older readers can mistake a summary for a result, or lose a lease."""
    columns = {row[1] for row in con.execute("PRAGMA table_info(operations)")}
    for name in ("internal_read", "reserve_bytes", "ack_pending", "short_allowed"):
        if name in columns and con.execute(
            f"SELECT 1 FROM operations WHERE {name}<>0 LIMIT 1"
        ).fetchone():
            raise ValueError("incompatible operation receipt")
    if "execution_outcome" in columns and con.execute(
        "SELECT 1 FROM operations WHERE execution_outcome IS NOT NULL AND "
        "(state<>execution_outcome OR result IS NULL OR error_code IS NOT NULL) LIMIT 1"
    ).fetchone():
        raise ValueError("incompatible operation outcome")
    tables = {row[0] for row in con.execute("SELECT name FROM sqlite_master WHERE type='table'")}
    for name in ("dvc_delivery", "dvc_review", "http_delivery", "http_result_ack"):
        if name in tables and con.execute(f"SELECT 1 FROM {name} LIMIT 1").fetchone():
            raise ValueError("delivery state requires current reader")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("stand", type=Path)
    try:
        check(parser.parse_args().stand)
    except (OSError, ValueError, KeyError, TypeError, sqlite3.Error) as error:
        raise SystemExit(f"STOP: {error}")
    print(
        "Offline checks passed. Keep writers stopped. Manual verification still required."
    )
