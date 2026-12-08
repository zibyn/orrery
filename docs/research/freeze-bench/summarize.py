#!/usr/bin/env python3
"""Median freeze/scan/copy/total per (rt, fs, n, mib, jobs) from run.sh grid output."""
import re, sys, statistics as st
from collections import defaultdict

rows = defaultdict(list)
execs = defaultdict(list)
for line in open(sys.argv[1]):
    kv = dict(re.findall(r"(\w+)=([\d.]+)", line))
    w = line.split()
    if "RESULT" in line:
        rows[(w[0], w[1], int(kv["n"]), int(kv["mib"]), int(kv["jobs"]))].append(kv)
    elif "exec_" in line:
        execs[(w[1], int(kv["n"]), int(kv["mib"]), w[4].split("=")[0])].append(int(kv["ms"]))

print("rt fs files MiB jobs | freeze scan copy total (ms, median of reps) | reflinks")
for k in sorted(rows):
    r = rows[k]
    med = lambda f: st.median(float(x[f]) for x in r)
    print(*k, "|", *(f"{med(f):.0f}" if f != "freeze_ms" else f"{med(f):.1f}" for f in ("freeze_ms", "scan_ms", "copy_ms", "total_ms")),
          "|", r[0]["reflinks"], "max_total", f"{max(float(x['total_ms']) for x in r):.0f}")
for k in sorted(execs):
    print("runsc", *k, execs[k])
