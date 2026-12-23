#!/usr/bin/env bash
# Run after helm dependency build; CHART_DIR may select a prepared chart copy.
set -euo pipefail
export CHART_DIR="${CHART_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
python3 - <<'PYTEST'
import os
import subprocess

base = [os.environ.get("HELM", "helm"), "template", "env-check", os.environ["CHART_DIR"],
        "--set", "secrets.existingSecret=env-check",
        "--set", "postgresql.enabled=false,kafka.enabled=false,redis.enabled=false,temporal.enabled=false",
        "--set", "env.FLEXPRICE_RATE=10"]

def doc(out, name):
    for d in out.split("---"):
        if "kind: Deployment" in d and "name: env-check-flexprice-" + name + "\n" in d:
            return d
    raise AssertionError("no deployment " + name)

def render(*settings):
    args = base.copy()
    for s in settings:
        args.extend(["--set-string", s])
    r = subprocess.run(args, capture_output=True, text=True)
    assert r.returncode == 0, r.stderr
    return r.stdout

out = render("consumer.extraEnv[0].name=FLEXPRICE_RATE,consumer.extraEnv[0].value=50",
             "api.extraEnv[0].name=FLEXPRICE_RATE,api.extraEnv[0].value=70")
for name, want in [("consumer", "50"), ("api", "70"), ("worker", "10")]:
    d = doc(out, name)
    assert d.count("name: FLEXPRICE_RATE") == 1, name + " must carry the key once"
    i = d.index("name: FLEXPRICE_RATE")
    assert 'value: "' + want + '"' in d[i:i + 80], name + " expected " + want
    print("PASS", name, want)

out = render("consumers.c1.replicaCount=1", "consumers.c1.extraEnv[0].name=FLEXPRICE_RATE,consumers.c1.extraEnv[0].value=90")
d = doc(out, "c1")
assert d.count("name: FLEXPRICE_RATE") == 1
print("PASS consumers.c1")

plain = render()
for name in ("consumer", "api"):
    assert doc(plain, name).count("name: FLEXPRICE_RATE") == 1
print("PASS no-override render keeps global env")
PYTEST
