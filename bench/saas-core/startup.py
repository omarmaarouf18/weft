#!/usr/bin/env python3
"""Time from `docker restart` to the first 2xx answer for a route that needs that service.

usage: startup.py fixtures.json [repeats]   (reads CONTAINER|ROUTE|ROLE triples, comma separated, from STARTUP_TARGETS)

This is what a user feels during a deploy, and it includes the gateway noticing the service is
back. Polls every 50 ms. The first run after a restart is the cold one; all runs are reported.
"""
import json, os, subprocess, sys, time, urllib.request, urllib.error

DEFAULT = ",".join([
    "staging-saas-auth-service|/api/v1/auth/user|user",
    "staging-saas-user-service|/api/v1/users/platform/config|user",
    "staging-saas-notification-service|/api/v1/notifications/history|user",
    "staging-saas-api-gateway|/health|",
])

def first_ok(base, route, token, limit=120.0):
    t0 = time.monotonic()
    while time.monotonic() - t0 < limit:
        req = urllib.request.Request(base + route)
        if token:
            req.add_header("Authorization", "Bearer " + token)
        try:
            with urllib.request.urlopen(req, timeout=2) as r:
                if 200 <= r.status < 300:
                    return time.monotonic() - t0
        except (urllib.error.URLError, OSError):
            pass
        time.sleep(0.05)
    return None

def main():
    fx = json.load(open(sys.argv[1]))
    repeats = int(sys.argv[2]) if len(sys.argv) > 2 else 3
    out = {}
    for item in os.environ.get("STARTUP_TARGETS", DEFAULT).split(","):
        name, route, role = item.split("|")
        token = fx["tokens"][role][0] if role else ""
        runs = []
        for _ in range(repeats):
            subprocess.run(["docker", "restart", "-t", "10", name], check=True, capture_output=True)
            runs.append(first_ok(fx["base_url"].rstrip("/"), route, token))
        out[name] = {"route": route, "seconds": [None if r is None else round(r, 2) for r in runs]}
    json.dump(out, sys.stdout, indent=2)
    print()

if __name__ == "__main__":
    main()
