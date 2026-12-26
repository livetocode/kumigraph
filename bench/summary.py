#!/usr/bin/env python3
"""Prints the results of bench/run.sh as a table: the median of the rounds, and whether the answers were the same."""
import glob, json, statistics, sys

about = {c["name"]: c for c in json.load(open(sys.argv[1]))}
runs = {b: [json.load(open(f)) for f in sorted(glob.glob("%s/%s-*.json" % (sys.argv[2], b)))] for b in ("dgraph", "pg")}


def at(ms, p):
    return ms[min(len(ms) - 1, len(ms) * p // 100)] if ms else float("nan")


def median(base, key, value):
    return statistics.median(value(r) for run in runs[base] for r in run if (r["case"], r["concurrency"]) == key)


def show(x):
    return "%.0f" % x if x >= 100 else "%.1f" % x if x >= 1 else "%.2f" % x


keys = [(r["case"], r["concurrency"]) for r in runs["pg"][0]]
print("| Case | Clients | Dgraph, req/s | Kumigraph, req/s | Ratio | Dgraph, p50 / p95 ms | Kumigraph, p50 / p95 ms |\n|---|---:|---:|---:|---:|---:|---:|")
for key in keys:
    rate = {b: median(b, key, lambda r: len(r["ms"]) / r["seconds"]) for b in runs}
    times = {b: "%s / %s" % (show(median(b, key, lambda r: at(r["ms"], 50))), show(median(b, key, lambda r: at(r["ms"], 95)))) for b in runs}
    print("| `%s` | %d | %s | %s | **%.1f×** | %s | %s |" % (*key, show(rate["dgraph"]), show(rate["pg"]), rate["pg"] / rate["dgraph"], times["dgraph"], times["pg"]))
print()
for name in dict.fromkeys(k[0] for k in keys):
    a, b = ([r for r in runs[x][0] if r["case"] == name and r.get("answers")] for x in ("dgraph", "pg"))
    if a and b and not about[name].get("writes"):
        same = sum(x == y for x, y in zip(a[0]["answers"], b[0]["answers"]))
        print("%-10s the same answer for %d of %d requests" % (name, same, len(b[0]["answers"])))
for b in runs:
    errors = {r["case"]: r.get("sample") for run in runs[b] for r in run if r["errors"]}
    n = sum(r["errors"] for run in runs[b] for r in run)
    print("%s: %d errors of %d requests %s" % (b, n, sum(len(r["ms"]) for run in runs[b] for r in run) + n, errors or ""))
