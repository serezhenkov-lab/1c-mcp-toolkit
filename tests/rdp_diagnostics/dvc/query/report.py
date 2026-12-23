"""Validate a standalone 41-call run and summarize nested wall times."""
from pathlib import Path
import csv
import math
import sys


def verify(path, local=False, series=None):
    with Path(path).open(encoding="utf-8-sig",newline="") as stream:
        rows=list(csv.DictReader(stream))
    total=41 if series is None else 21
    if len(rows)!=total or len({r["id"] for r in rows})!=total:
        raise ValueError(f"Expected {total} unique responses")
    for i,row in enumerate(rows):
        pause=4 if not local and (i>20 or (series==1 and i>0)) else 0
        if not row["id"] or int(row["index"])!=i or int(row["pause_s"])!=pause:
            raise ValueError(f"Unexpected sequence at {i}")
        for k in ("sdk_ms","bridge_ms","component_ms"):
            row[k]=float(row[k])
        if not (math.isfinite(row["sdk_ms"]) and 0<row["component_ms"]<=row["bridge_ms"]<=row["sdk_ms"]):
            raise ValueError(f"Nested timings out of bounds at {i}")
        for k in ("request_bytes","reply_bytes"):
            if not 0<int(row[k])<=1500:
                raise ValueError(f"Invalid message size at {i}")
        row["transport_ms"]=row["bridge_ms"]-row["component_ms"]
        row["other_ms"]=row["sdk_ms"]-row["bridge_ms"]
    return rows


def report(rows):
    print("warmup",rows[0]["sdk_ms"])
    for start in range(1,len(rows),20):
        group=rows[start:start+20]
        print("pause",group[0]["pause_s"],"ranks 10 / 19 / max / mean")
        for key in ("sdk_ms","bridge_ms","component_ms","transport_ms","other_ms"):
            a=sorted(r[key] for r in group)
            print(key, *(round(v,3) for v in (a[9],a[18],a[-1],sum(a)/20)))
        for key in ("request_bytes","reply_bytes"):
            print(key,sorted({int(r[key]) for r in group}))


if __name__=="__main__":
    if "--split" in sys.argv:
        groups=[verify(sys.argv[i+1],"--local" in sys.argv,i) for i in range(2)]
        if len({r["id"] for g in groups for r in g})!=42:
            raise ValueError("Repeated ID across series")
        for g in groups:
            report(g)
    else:
        report(verify(sys.argv[1],"--local" in sys.argv))
