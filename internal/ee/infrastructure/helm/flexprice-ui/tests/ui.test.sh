#!/usr/bin/env bash
# helm-template assertions for the flexprice-ui chart.
# Run: bash tests/ui.test.sh
set -euo pipefail

CHART_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SHA=0123456789abcdef0123456789abcdef01234567
fail=0
pass=0
check() {
  local desc="$1"; shift
  if "$@"; then pass=$((pass+1)); else echo "  FAIL: $desc"; fail=$((fail+1)); fi
}
has()   { grep -qE "$1" <<<"$OUT"; }
hasnt() { ! grep -qE "$1" <<<"$OUT"; }
render() { helm template t "$CHART_DIR" --set ref=$SHA --set bucket=b --set awsRegion=ap-south-1 "$@" 2>&1; }
jobname() { render "$@" | awk '/^kind: Job/{j=1} j&&/^  name:/{print $2; exit}'; }
expect_fail() {
  local desc="$1" msg="$2"; shift 2
  local rc=0
  OUT="$(helm template t "$CHART_DIR" "$@" 2>&1)" || rc=$?
  check "$desc exits non-zero" test "$rc" -ne 0
  check "$desc message" has "$msg"
}

echo "== source=front =="
OUT="$(render --set source=front)"
check "Job"                 has '^kind: Job'
check "ServiceAccount"      has '^kind: ServiceAccount'
check "front repo"          has 'flexprice-front'
check "npm ci"              has 'npm ci'
check "node22 digest"       has 'node:22-bookworm@sha256:0557ac14'
check "no secretKeyRef"     hasnt 'secretKeyRef'

echo "== source=portal =="
OUT="$(render --set source=portal --set gitToken.existingSecret=gt)"
check "pnpm build"          has 'pnpm --filter console build'
check "portal dist"         has 'apps/console/dist'
check "node24 digest"       has 'node:24-bookworm@sha256:9a870218441ce75f25e49dff2ab2a8eefd47004b77da810b4b51986adf4cffcc'
check "clone digest"        has 'alpine/git:v2.52.0@sha256:4a0e72d49596a1f5d3701aeedafdadc5c0da4062be4657c7bdc4017387f591cc'
check "secret referenced once" test "$(grep -c 'name: gt' <<<"$OUT")" -eq 1
CLONE="$(awk '/- name: clone/{c=1;next} /- name: build/{c=0} c' <<<"$OUT")"
check "secret under clone" grep -q 'name: gt' <<<"$CLONE"
BUILD="$(awk '/- name: build/{c=1;next} /containers:/{c=0} c' <<<"$OUT")"
check "no secret in build" bash -c '! grep -q "secretKeyRef\|GIT_TOKEN" <<<"$0"' "$BUILD"
check "fetch by sha"        has 'fetch --depth 1 origin "\$REPO_REF"'
check "auth header"         has 'http.extraHeader'

echo "== hook =="
OUT="$(render --set source=front)"
check "hook events"         has 'post-install,post-upgrade'
check "delete succeeded"    has '"helm.sh/hook-delete-policy": hook-succeeded$'
check "not hook-failed"     hasnt 'hook-failed'
OUT="$(render --set source=front --set asHook=false)"
check "no hook"             hasnt 'helm.sh/hook'

echo "== job name =="
a="$(jobname --set source=front)"
b="$(jobname --set source=front --set buildEnv.VITE_X=1)"
c="$(jobname --set source=portal --set gitToken.existingSecret=gt)"
check "env changes name"    test "$a" != "$b"
check "source changes name" test "$a" != "$c"

echo "== service account =="
OUT="$(render --set source=front --set serviceAccount.create=false --set serviceAccount.name=ui)"
check "no SA kind"          hasnt 'kind: ServiceAccount'
check "uses named SA"       has 'serviceAccountName: ui'

echo "== gcp =="
OUT="$(render --set source=front --set cloud=gcp --set tokenAudience=p.svc.id.goog)"
check "gcloud rsync"        has 'gcloud storage rsync'
check "automount off"       has 'automountServiceAccountToken: false'

echo "== failures =="
expect_fail "branch ref"    "40-char" --set ref=main --set bucket=b --set awsRegion=r --set source=front
expect_fail "short ref"     "40-char" --set ref=abc1234 --set bucket=b --set awsRegion=r --set source=front
expect_fail "no bucket"     "bucket is required" --set ref=$SHA --set awsRegion=r --set source=front
expect_fail "portal no token" "gitToken.existingSecret" --set ref=$SHA --set bucket=b --set awsRegion=r --set source=portal
expect_fail "aws no region" "awsRegion is required" --set ref=$SHA --set bucket=b --set source=front
expect_fail "bad source"    "source must be" --set ref=$SHA --set bucket=b --set awsRegion=r --set source=other
expect_fail "sa no name"    "serviceAccount.name is required" --set ref=$SHA --set bucket=b --set awsRegion=r --set source=front --set serviceAccount.create=false
expect_fail "gcp no audience" "tokenAudience is required" --set ref=$SHA --set bucket=b --set source=front --set cloud=gcp

echo
if [[ "$fail" -gt 0 ]]; then
  echo "UI TESTS: $pass passed, $fail FAILED"; exit 1
fi
echo "UI TESTS: all $pass passed"
