"""Verify the idle/reconnect stand and report CPU as a fraction of one logical CPU."""
import csv
import json
import math
import sys
from pathlib import Path


def ranks(values):
    a = sorted(values)
    if not a:
        return []
    return [round(a[math.ceil(q*len(a))-1], 3) for q in (.5,.95,1)]


def require(condition, detail):
    if not condition:
        raise ValueError(detail)


def verify(folder):
    def read(name):
        return json.loads((folder/name).read_text(encoding="utf-8-sig"))

    ready = read("ready.json")
    remote = ready["remote"]
    require(ready["userChecked"] and ready["id"]==folder.name,"Preflight mismatch")
    for marker in ("sdk-complete","closed"):
        require((folder/marker).is_file(),marker)
    with (folder/"timings.csv").open(newline="") as stream:
        rows = list(csv.DictReader(stream))
    data = read("metrics.json")
    reconnect = (folder/"reconnected.json").exists()
    n = 62 if reconnect else 41
    require(len(rows)==len(data)==n and len({r["id"] for r in rows})==n,"Response count or duplicate ID")
    if remote:
        require((folder/"forwarded-41.txt").read_text()==rows[-1]["id"],"Receipt mismatch")
    samples = [m[key] for m in data for key in ("before","after")]
    require(len({(v["pid"],v["created"]) for v in samples})==1,"1C restarted")
    for a,b in zip(samples,samples[1:]):
        require(b["ms"]>=a["ms"] and b["cpu"]>=a["cpu"],"Clock regression")
    for i,(r,m) in enumerate(zip(rows,data)):
        require(int(r["index"])==i and r["id"]==m["id"] and r["id"],"Sequence mismatch")
        require(int(r["pause_s"])==((120 if remote else 2) if i==1 else 0),"Pause mismatch")
        require(m["epoch"]==int(reconnect and i>=21),"Unexpected channel")
        require(0<float(r["component_ms"])<=float(r["bridge_ms"])<=float(r["sdk_ms"]),"Timing mismatch")
    ui = read("ui.json")

    def phase(start,end):
        elapsed = end["ms"]-start["ms"]
        cpu = (end["cpu"]-start["cpu"])/10000
        probes = [s["ms"] for s in ui if (s["tick"]-start["ms"])%2**32<elapsed]
        return dict(elapsed_ms=elapsed,cpu_ms=cpu,cpu_pct=round(100*cpu/elapsed,3),
                    private_delta_KiB=(end["private"]-start["private"])/1024,
                    probes=len(probes),probe_failed=sum(x<0 for x in probes),
                    probe_ms=ranks(x for x in probes if x>=0))

    def batch(first,last):
        return dict(**phase(data[first]["before"],data[last]["after"]),
                    count=last-first+1,sdk_ms=ranks(float(r["sdk_ms"]) for r in rows[first:last+1]))

    idle = phase(data[0]["after"],data[1]["before"])
    require(idle["elapsed_ms"]>=int(rows[1]["pause_s"])*1000,"Insufficient idle interval")
    result = dict(remote=remote,version=ready["version"],responses=n,idle=idle,
                  timeouts=data[1]["timeouts"],first_after_idle_ms=float(rows[1]["sdk_ms"]),
                  load=batch(1,20 if reconnect else 40),
                  peak_sampled_private_MiB=round(max(v["private"] for v in samples)/2**20,2))
    if reconnect:
        change = read("reconnected.json")
        require(not remote or change["changed"],"Same RDP client")
        result.update(change=change,error=data[21]["lost"],first_after_reconnect_ms=float(rows[21]["sdk_ms"]),
                      terminal_gap_through_first_ms=data[21]["recovery_ms"],
                      first_request=phase(data[21]["before"],data[21]["after"]),
                      resumed=batch(22,61),last_twenty=batch(42,61))
    for key in ("idle","load","resumed"):
        if key in result:
            require(result[key]["probes"]>0,"No matching UI probes for "+key)
    return result


if __name__=="__main__":
    print(json.dumps(verify(Path(sys.argv[1])),indent=2))
