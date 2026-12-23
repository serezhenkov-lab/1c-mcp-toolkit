"""Aggregate terminal-only samples, omitting identifiers and absolute timestamps."""
import csv
from datetime import datetime
import json
from pathlib import Path
from statistics import median
import sys


def require(ok, message):
    if not ok:
        raise ValueError(message)


def summarize(source):
    events = [json.loads(s) for s in (source/"results.jsonl").read_text().splitlines()]
    samples = list(csv.DictReader((source/"memory.csv").read_text("ascii").splitlines()))
    require(len({s["pid"] for s in samples}) == 1, "PID changed")
    for s in samples:
        s["time"] = datetime.fromisoformat(s["utc"].replace("Z","+00:00")).timestamp()
    gaps = [b["time"]-a["time"] for a,b in zip(samples,samples[1:])]
    require(min(gaps)>0, "non-monotone samples")
    clocks = {e["phase"]: e for e in events if e["step"]=="clock"}
    large = [e for e in events if e["step"]=="large"]
    require([(e["phase"],e["index"]) for e in large]==[(str(i),j) for i in range(7) for j in range(2)],"batches")
    require(any(e["step"]=="verified" and e["count"]==31 for e in events),"missing receipts")
    require([e["index"] for e in events if e["step"]=="online"]==[1,2,3],"reconnect count")
    rows=[]
    for e in events:
        if e["step"]!="rest":
            continue
        label=e["phase"]
        clock=clocks[label]
        finish=clock["terminal"]/1000-62135596800
        margin=max(2,clock["end"]-clock["begin"]+1)
        tail=[s for s in samples if finish-margin-20<=s["time"]<finish-margin]
        require(len(tail)>=16,"missing samples "+label)
        def mid(key):
            return median(int(s[key]) for s in tail)
        elapsed=tail[-1]["time"]-tail[0]["time"]
        cpu=(int(tail[-1]["cpu"])-int(tail[0]["cpu"]))/elapsed/10
        rows.append(dict(phase=label,elapsed_s=round(finish-samples[0]["time"],1),
                         samples=len(tail),private_mib=round(mid("private")/1048576,2),
                         working_mib=round(mid("working")/1048576,2),
                         handles=mid("handles"),threads=mid("threads"),cpu_pct=round(cpu,2)))
    require(len(rows)==12,"rest count")
    print("samples",len(samples),"gap_max_s",round(max(gaps),2),"peak_mib",
          round(max(int(s["private"]) for s in samples)/1048576,2),"sizes",sorted({e["size"] for e in large}))
    return rows, samples, large


if __name__=="__main__":
    rows, samples, large = summarize(Path(sys.argv[1]))
    target=Path(sys.argv[2])
    target.mkdir(parents=True,exist_ok=True)
    for name, values in [
        ("rest",rows),
        ("samples",[dict(elapsed_s=round(s["time"]-samples[0]["time"],3),
                         **{k:s[k] for k in ("private","working","handles","threads","cpu")}) for s in samples]),
        ("large",[{k:e[k] for k in ("phase","index","ms","size")} for e in large])
    ]:
        with (target/(name+".csv")).open("w",newline="") as out:
            writer=csv.DictWriter(out,fieldnames=values[0].keys(),lineterminator="\n")
            writer.writeheader()
            writer.writerows(values)
    print((target/"rest.csv").read_text())
