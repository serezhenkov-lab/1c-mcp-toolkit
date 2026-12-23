"""Check the paired MCP061 CSV before comparing transport timings."""
import csv
import math
import sys
from pathlib import Path

cases = [(1, 1, 0)]
for size in (4, 16, 32, 64):
    cases.extend([(size, 1, 0), (1, size, 0)])
cases.extend([(64, 64, 0), (64, 64, 1)])


def report(path):
    with path.open(encoding="utf-8-sig", newline="") as f:
        rows = list(csv.DictReader(f))
    if len(rows) != len(cases) * 42:
        raise ValueError(f"expected 462 rows, got {len(rows)}")
    summary = []
    for j, (up, down, noise) in enumerate(cases):
        times = [[], []]
        volumes = [0, 0]
        for i, row in enumerate(rows[j*42:(j+1)*42]):
            mode = (i % 2) ^ ((i // 2) % 2)
            actual = tuple(int(row[k]) for k in
                           ("seq", "terminal_bytes", "pc_bytes", "noise", "zip", "warmup"))
            expected = (j*21+i//2+1, up*1024, down*1024, noise, mode, int(i < 2))
            if actual != expected:
                raise ValueError((actual, expected))
            ms = float(row["ms"])
            if not (math.isfinite(ms) and ms > 0):
                raise ValueError(ms)
            for key, size in (("tx_frame", up), ("rx_frame", down)):
                n = int(row[key])
                if not 20 < n <= size*1024+20 or (not mode and n != size*1024+20):
                    raise ValueError((key, n))
                if i >= 2:
                    volumes[mode] += n
            if i >= 2:
                times[mode].append(ms)
        plain, zipped = map(sorted, times)
        summary.append((up, down, noise, plain[9], plain[18], zipped[9], zipped[18],
                        100*(1-volumes[1]/volumes[0]), 100*(1-zipped[9]/plain[9])))
    return summary


if __name__ == "__main__":
    results = report(Path(sys.argv[1]))
    print("terminal_KiB PC_KiB noise plain_p50 plain_p95 zip_p50 zip_p95 saved_bytes_pct saved_time_pct")
    for row in results:
        print(*row[:3], *(f"{value:.2f}" for value in row[3:]))
