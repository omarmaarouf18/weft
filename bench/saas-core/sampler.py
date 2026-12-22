#!/usr/bin/env python3
"""Sample CPU and memory of every running container until killed.

usage: sampler.py stats.csv [name-prefix]

Writes epoch,container,cpu_percent,mem_bytes. `docker stats --no-stream` is polled in a loop (about
one sample every 1 to 2 seconds): simple and robust, at the cost of resolution. The memory figure is
docker's usage minus page cache, the number `docker stats` itself shows.
"""
import re, subprocess, sys, time

UNITS = {"b": 1, "kib": 2**10, "mib": 2**20, "gib": 2**30, "kb": 1e3, "mb": 1e6, "gb": 1e9}

def to_bytes(text):
    m = re.match(r"([\d.]+)\s*([A-Za-z]+)", text.strip())
    return float(m.group(1)) * UNITS[m.group(2).lower()] if m else 0.0

def main():
    out, prefix = sys.argv[1], (sys.argv[2] if len(sys.argv) > 2 else "")
    with open(out, "a", buffering=1) as f:
        while True:
            r = subprocess.run(["docker", "stats", "--no-stream", "--format", "{{.Name}}|{{.CPUPerc}}|{{.MemUsage}}"],
                               capture_output=True, text=True)
            now = time.time()
            for line in r.stdout.splitlines():
                try:
                    name, cpu, mem = line.split("|")
                    if name.startswith(prefix):
                        f.write(f"{now:.1f},{name},{cpu.strip().rstrip('%')},{to_bytes(mem.split('/')[0]):.0f}\n")
                except ValueError:
                    continue

if __name__ == "__main__":
    main()
