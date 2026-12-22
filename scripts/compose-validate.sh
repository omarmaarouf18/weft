#!/usr/bin/env bash
# scripts/compose-validate.sh — validate deploy/docker-compose.yml, alone and
# with the mTLS overlay deploy/docker-compose.mtls.yml, with placeholder
# values (never real secrets). Also parses the staging overlays of the ports
# (ports/*/staging) and the bench limits file as YAML: they need saas-core's base
# file to be rendered by Compose, so only their syntax is checked here.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT/deploy"
env_file="$(mktemp)"
trap 'rm -f "$env_file"' EXIT
grep -oE '\$\{[A-Z0-9_]+' docker-compose.yml | sed 's/\${//' | sort -u | sed 's/$/=CHANGE_ME_placeholder/' >"$env_file"
docker compose -f docker-compose.yml --env-file "$env_file" config --quiet
docker compose -f docker-compose.yml -f docker-compose.mtls.yml --env-file "$env_file" config --quiet
cd "$ROOT"
if python3 -c 'import yaml' 2>/dev/null; then
	python3 - ports/*/staging/docker-compose.weft.yml bench/saas-core/docker-compose.limits.yml <<'PY'
import sys, yaml

class Loader(yaml.SafeLoader):
    pass

# Compose tags such as !override are not standard YAML: accept and ignore them.
Loader.add_multi_constructor("!", lambda loader, suffix, node: None)
bad = 0
for path in sys.argv[1:]:
    try:
        with open(path) as f:
            yaml.load(f, Loader)
    except yaml.YAMLError as e:
        bad += 1
        print(f"{path}: {str(e).splitlines()[0]} ({e.problem_mark})", file=sys.stderr)
sys.exit(1 if bad else 0)
PY
else
	echo "compose: staging overlays not parsed (PyYAML missing)" >&2
fi
echo "compose: OK"
