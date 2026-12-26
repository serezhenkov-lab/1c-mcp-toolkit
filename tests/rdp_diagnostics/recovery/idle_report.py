"""Summarise a complete TASK-092 run. No network, database, or command contents."""
import argparse
import math
from pathlib import Path
import re
from statistics import median

MODES = ("fixed", "snapshot", "adaptive")
COLUMNS = ("cpu", "sql", "read", "write", "other")
ROW = re.compile(
    r"idle_result n=(1|10|50) mode=(fixed|snapshot|adaptive) round=([123]) "
    r"sec=([\d.]+) cpu=([\d.]+) sql=([\d.]+) read=([\d.]+) write=([\d.]+) "
    r"other=([\d.]+) ms=\[([\d. ]+)]"
)


def summary(text, local=False):
    name = "TestFileIdleMeasurement" if local else "TestFileIdleRedirected"
    bench = "BENCH ONLY" in text or "fixed control without disconnect" in text
    if bench and (local or "Disconnect mstsc" in text or "first response after reconnect" in text):
        raise ValueError("В одном журнале смешаны разные режимы испытаний")
    if (text.count("--- PASS: " + name + " (") != 1 or "--- FAIL:" in text
            or (not local and text.count("246 distinct queries and receipts. Returned to fixed polling.") != 1)):
        raise ValueError("Нет единственного успешно завершённого прогона")
    values = {}
    for line in text.splitlines():
        if "idle_result " not in line:
            continue
        match = ROW.search(line)
        if not match:
            raise ValueError("Неполная строка измерения")
        n, mode, series, elapsed, *metrics, latency = match.groups()
        samples = list(map(float, latency.split()))
        rate = dict(zip(COLUMNS, map(float, metrics)))
        k = int(n), mode, int(series)
        if (k in values or len(samples) != 8 or not 0 < float(elapsed) < 3600 or
                not all(math.isfinite(v) and v >= 0 for v in [*samples, *rate.values()])):
            raise ValueError("Повтор либо неверное число наблюдений")
        values[k] = rate, samples
    if len(values) != 27:
        raise ValueError(f"Нужно 27 серий, получено {len(values)}")
    lines = [
        "| Каналы | Режим | CPU, % | SQL/с | Чтения/с | Записи/с | Прочее/с | Медиана, мс | p95, мс | p95 серий, мс |",
        "|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|",
    ]
    comparisons = [
        "| Каналы | Режим | Снижение CPU | Снижение SQL | Снижение чтений | Δ p95, мс | Порог нагрузки |",
        "|---:|---|---:|---:|---:|---:|---|",
    ]
    for n in (1, 10, 50):
        baseline = {}
        initial_p95 = 0
        for mode in MODES:
            records = [values[n, mode, i] for i in (1, 2, 3)]
            all_ms = sorted(ms for _, sample in records for ms in sample)
            maxima = [max(sample) for _, sample in records]
            cells = [str(n), mode]
            delta = {}
            targets = ("sql",) if mode == "snapshot" else ("cpu", "read")
            gain = True
            for metric in COLUMNS:
                series = [rates[metric] for rates, _ in records]
                cells.append(f"{median(series):.2f} [{min(series):.2f}–{max(series):.2f}]")
                if mode == "fixed":
                    baseline[metric] = series
                    continue
                reference = median(baseline[metric])
                decrease = 100 * (1 - median(series) / reference) if reference else 0
                delta[metric] = f"{decrease:.1f}%" if reference else "н.д."
                if metric in targets and (decrease < 15 or max(series) >= min(baseline[metric])):
                    gain = False
            if mode == "fixed":
                initial_p95 = all_ms[22]
            else:
                comparisons.append("| " + " | ".join([
                    str(n), mode, delta["cpu"], delta["sql"], delta["read"],
                    f"{all_ms[22]-initial_p95:+.2f}", "достигнут" if gain else "не достигнут",
                ]) + " |")
            cells.extend([f"{median(all_ms):.2f}", f"{all_ms[22]:.2f}", f"{min(maxima):.2f}–{max(maxima):.2f}"])
            lines.append("| " + " | ".join(cells) + " |")
    if bench:
        lines[:0] = ["**BENCH ONLY** — измерение без разрыва mstsc. Восстановление связи не проверялось.", ""]
    return "\n".join(lines + [""] + comparisons)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("log", type=Path)
    parser.add_argument("--local", action="store_true", help="Parse the original local mock experiment")
    args = parser.parse_args()
    raw = args.log.read_bytes()
    encoding = "utf-16" if raw.startswith((b"\xff\xfe", b"\xfe\xff")) else "utf-8-sig"
    print(summary(raw.decode(encoding), args.local))
