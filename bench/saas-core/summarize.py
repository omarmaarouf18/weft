#!/usr/bin/env python3
"""Turn the docker stats samples of a run into per-scenario resource numbers.

usage: summarize.py stats.csv windows.csv > resources.json

stats.csv    epoch,container,cpu_percent,mem_bytes       (one row per container per second)
windows.csv  scenario,start_epoch,end_epoch              (written by run.sh around each scenario)

For each scenario and container: peak and mean memory (MiB), mean and max CPU (percent of one
core), and the sample count. Samples outside every window (start-up, idle) go under "_idle".
"""
import csv, json, sys
from collections import defaultdict

def main(stats_path, windows_path):
    windows = [(r[0], float(r[1]), float(r[2])) for r in csv.reader(open(windows_path)) if r]
    acc = defaultdict(lambda: {"mem": [], "cpu": []})
    for r in csv.reader(open(stats_path)):
        if len(r) < 4:
            continue
        ts, name, cpu, mem = float(r[0]), r[1], float(r[2]), float(r[3])
        scen = next((w[0] for w in windows if w[1] <= ts <= w[2]), "_idle")
        acc[(scen, name)]["mem"].append(mem)
        acc[(scen, name)]["cpu"].append(cpu)
    out = {}
    for (scen, name), v in sorted(acc.items()):
        mem, cpu = v["mem"], v["cpu"]
        out.setdefault(scen, {})[name] = {
            "mem_peak_mib": round(max(mem) / 2**20, 1),
            "mem_mean_mib": round(sum(mem) / len(mem) / 2**20, 1),
            "cpu_mean_pct": round(sum(cpu) / len(cpu), 1),
            "cpu_max_pct": round(max(cpu), 1),
            "samples": len(mem),
        }
    json.dump(out, sys.stdout, indent=2)
    print()

if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    main(sys.argv[1], sys.argv[2])
