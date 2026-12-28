#!/usr/bin/env bash
# Run after helm dependency build; CHART_DIR may select a prepared chart copy.
set -euo pipefail
export CHART_DIR="${CHART_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
python3 - <<'PYTEST'
import os
import re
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

def values(d, key):
    return re.findall(r"- name: " + key + r"\n\s+value: \"?([^\"\n]*)\"?", d)

def render(*settings):
    args = base.copy()
    for s in settings:
        args.extend(["--set-string", s])
    r = subprocess.run(args, capture_output=True, text=True)
    assert r.returncode == 0, r.stderr
    return r.stdout

# Duplicate names break upgrade patches, so each name renders once.
out = render("consumer.extraEnv[0].name=FLEXPRICE_RATE,consumer.extraEnv[0].value=50",
             "api.extraEnv[0].name=FLEXPRICE_RATE,api.extraEnv[0].value=70")
for name, want, n in [("consumer", "50", 1), ("api", "70", 1), ("worker", "10", 1)]:
    got = values(doc(out, name), "FLEXPRICE_RATE")
    assert got == [want] * n, (name, got)
    print("PASS", name, got)

out = render("consumers.c1.replicaCount=1", "consumers.c1.extraEnv[0].name=FLEXPRICE_RATE,consumers.c1.extraEnv[0].value=90")
got = values(doc(out, "c1"), "FLEXPRICE_RATE")
assert got == ["90"], got
print("PASS consumers.c1", got)

got = values(doc(render(), "consumer"), "FLEXPRICE_RATE")
assert got == ["10"], got
print("PASS no override keeps one global entry")

out = render("extraEnv[0].name=BASE,extraEnv[0].value=a",
             "extraEnv[1].name=DERIVED,extraEnv[1].value=$(BASE)",
             "consumer.extraEnv[0].name=BASE,consumer.extraEnv[0].value=b",
             "consumer.extraEnv[1].name=ONLY_CONSUMER,consumer.extraEnv[1].value=c")
d = doc(out, "consumer")
assert d.index("name: BASE") < d.index("name: DERIVED"), "first BASE must precede its reference"
assert values(d, "BASE") == ["b"], values(d, "BASE")
assert values(d, "ONLY_CONSUMER") == ["c"]
assert d.index("name: ONLY_CONSUMER") > d.index("name: TMPDIR"), "new-only overrides keep their place"
print("PASS $(NAME) references see the override")
PYTEST
