"""Reduce only complete runs. Do not copy tokens, request contents, paths or IDs."""
import csv
from datetime import datetime
import json
from math import ceil
from pathlib import Path
import shutil
import sqlite3
import sys
import tempfile

sys.path.insert(0,str(Path(__file__).resolve().parents[1]))
from trace_report import client,check

def pct(values,p):
    return sorted(values)[ceil(len(values)*p/100)-1]

def stamp(s):
    return datetime.fromisoformat(s.replace("Z","+00:00")).timestamp()

def resource(rows,begin,end):
    allrows=[r for r in rows if begin<=stamp(r["utc"])<=end]
    active=[r for r in allrows if r["visible"]=="1"]
    check(len(active)>=2,"visible window missing")
    a,b=active[0],active[-1]
    elapsed=stamp(b["utc"])-stamp(a["utc"])
    ok=[float(r["ms"]) for r in active if r["ok"]=="1"]
    return dict(seconds=round(elapsed,2),cpu_core_pct=round((float(b["cpu"])-float(a["cpu"]))/elapsed/10,2),
        peak_private_mib=round(max(int(r["private"]) for r in active)/1048576,1),
        probes=len(active),invisible=len(allrows)-len(active),failed=len(active)-len(ok),
        failed_ge_1900ms=sum(r["ok"]=="0" and float(r["ms"])>=1900 for r in active),
        p95_ok_ms=round(pct(ok,95),3) if ok else None,max_ok_ms=max(ok,default=None),
        io={k:int(b[k])-int(a[k]) for k in ("read","write","other")})

def file_metrics(folder,base):
    # Work on a snapshot after the client exits. SQLite may have a hot journal.
    with tempfile.TemporaryDirectory() as tmp:
        for f in (folder/"journal").glob("operations.sqlite3*"):
            shutil.copyfile(f,Path(tmp)/f.name)
        con=sqlite3.connect(Path(tmp)/"operations.sqlite3")
        try:
            check(con.execute("pragma integrity_check").fetchone()==("ok",),"database integrity")
            ids=[r[0].lower() for r in con.execute("SELECT id FROM file_dispatch WHERE tool='execute_query' AND state='finished' AND cleaned=1 AND ack_reaped=1 ORDER BY rowid")]
            check(len(set(ids))==len(ids)==41,"41 unique and acknowledged commands")
        finally:
            con.close()
    trace=json.loads((folder/"trace.json").read_text(encoding="utf-8-sig"))["rows"]
    parts=list(client(trace,ids))
    # Count high-level BSL calls on the successful path from search to publication.
    # Exclude polling, lock acquisition, late ACK, second state publication and OS internals.
    spans={"search":1,"request_size":1,"request":1,"recheck":1,"running":1,
           "fence_write":1,"fence_move":1,"probe_stat":2,"probe_read":1,
           "presence_write":1,"presence_move":1,"ack_absent":2,"running_check":2,
           "fence_read":1,"write_start":1,"response_write":1,"response_check":2,"response_move":1}
    if base:
        spans["probe_current"]=1
    slice_rows=[]
    window=[]
    for j,row in enumerate(trace):
        if row["stage"]=="search":
            slice_rows=[j]
        elif row["stage"]=="response_move":
            start,=slice_rows
            costs={}
            for i in range(start,j+1):
                key=trace[i]["stage"]
                if key in spans:
                    check(key not in costs,"duplicate file stage")
                    costs[key]=trace[i]["ms"]-trace[i-1]["ms"]
            check(costs.keys()==spans.keys(),"missing file stage")
            window.append((trace[start-1]["ms"]/1000-62135596800, row["ms"]/1000-62135596800))
            parts[len(window)-1].update(file_ms=sum(costs.values()),file_calls=sum(spans.values()))
            slice_rows=[]
    check(len(window)==41,"window count")
    return parts,window

def directory_activity(trace,begin,end):
    # Same observable operations in each interval. Count only complete spans.
    weights={"lock_size":1,"current":1,"session":1,"search":1,
             "probe_stat":2,"probe_read":1,"presence_write":1,"presence_move":1}
    calls=ms=0
    for prev,row in zip(trace,trace[1:]):
        if row["stage"] not in weights:
            continue
        if begin<=prev["ms"]/1000-62135596800<=row["ms"]/1000-62135596800<=end:
            calls+=weights[row["stage"]]
            ms+=row["ms"]-prev["ms"]
    return {"calls":calls,"ms":ms}


def summarize(folder,label):
    lines=[json.loads(s) for s in (folder/"results.jsonl").read_text(encoding="utf-8").splitlines()]
    samples=[r for r in lines if r["step"]=="sample"]
    check([(r["phase"],r["index"]) for r in samples]==[("warmup",0)]+[(s,i) for s in ("burst","pause") for i in range(20)],"series")
    check(all(r["ok"] for r in samples),"bad result")
    windows=list(csv.DictReader((folder/"window.csv").read_text(encoding="ascii").splitlines()))
    dvc=label=="DVC"
    out={"label":label,"warmup_ms":samples[0]["ms"],"response_bytes":sorted({r["bytes_out"] for r in samples})}
    if dvc:
        check(any(r["step"]=="verified" and r["count"]==47 for r in lines),"resume validation")
        times=[r for r in lines if r["step"]=="clock"]
        best=min(times,key=lambda r:r["end"]-r["begin"])
        skew=best["terminal"]/1000-62135596800-(best["end"]+best["begin"])/2
        out["clock_bound_ms"]=round((best["end"]-best["begin"])*500,1)
        intervals=[(stamp(r["start"])+skew,stamp(r["utc"])+skew) for r in samples]
        out["resume_ms"]=[r["ms"] for r in lines if r["step"]=="resume"]
        check(len(out["resume_ms"])==6,"resume count")
        ts={r["step"]:stamp(r["utc"]) for r in lines}
        out["resume_window"]=resource(windows,ts["reconnected"]+skew-1,ts["resume"]+skew+1)
        out["offline_s"]=round(ts["reconnected"]-ts["offline"],2)
        out["bound_ready_ms"]=round((ts["ready"]-ts["bound"])*1000,1)
    else:
        check(json.loads((folder/"manifest.json").read_text())["proxy_version"].endswith(label.split("-")[-1]),"wrong build")
        metrics,intervals=file_metrics(folder,label.endswith("L56"))
    trace=[] if dvc else json.loads((folder/"trace.json").read_text(encoding="utf-8-sig"))["rows"]
    def period(begin,end):
        return dict(resource(windows,begin,end),directory_subset=directory_activity(trace,begin,end))
    out["idle"]=period(intervals[0][1]+10,intervals[0][1]+29)
    calls=[]
    for phase,offset in (("burst",1),("pause",21)):
        batch=samples[offset:offset+20]
        ms=[r["ms"] for r in batch]
        row=dict(p50=pct(ms,50),p95=pct(ms,95),maximum=max(ms),
                 window=period(intervals[offset][0],intervals[offset+19][1]))
        if not dvc:
            for field in ("file_ms","file_calls","busy","ack","receive_ms","publish","execute_end"):
                values=[m[field] for m in metrics[offset:offset+20]]
                row[field]=[pct(values,50),pct(values,95)]
        row["holds"]=sum(r.get("checks",0)>1 for r in batch)
        row["admission_ms"]=round(sum(r["admission_ms"] for r in batch if r.get("checks")),3)
        out[phase]=row
        for i,r in enumerate(batch):
            calls.append([label,phase,i+1,r["ms"],r["admission_ms"] if r.get("checks") else 0,
                          *([0,0] if dvc else [metrics[offset+i][k] for k in ("file_calls","file_ms")])])
    return out,calls

if __name__=="__main__":
    outdir=Path(sys.argv[1])
    outdir.mkdir(parents=True,exist_ok=True)
    for arg in sys.argv[2:]:
        label,path=arg.split("=",1)
        result,calls=summarize(Path(path),label)
        print(json.dumps(result))
        (outdir/(label+".json")).write_text(json.dumps(result,indent=2)+"\n")
        with (outdir/(label+".csv")).open("w",newline="") as f:
            writer=csv.writer(f,lineterminator="\n")
            writer.writerow(["label","phase","index","sdk_ms","admission_ms","file_calls","file_ms"])
            writer.writerows(calls)
