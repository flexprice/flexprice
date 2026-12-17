#!/usr/bin/env bash
# Helm template assertions.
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
check "default no GCS delete" hasnt 'delete-unmatched'

echo "== configmap, SA, order =="
OUT="$(render --set source=front)"
CM="$(awk '/^kind: ConfigMap/{c=1} /^---/{c=0} c' <<<"$OUT")"
SAY="$(awk '/^kind: ServiceAccount/{c=1} /^---/{c=0} c' <<<"$OUT")"
check "configmap has ref"    grep -q "$SHA" <<<"$CM"
check "configmap not hook"   bash -c '! grep -q helm.sh/hook <<<"$0"' "$CM"
check "SA rendered"          test -n "$SAY"
check "SA not hook"          bash -c '! grep -q helm.sh/hook <<<"$0"' "$SAY"
check "bucket changes name"  test "$(jobname --set source=front)" != "$(jobname --set source=front --set bucket=other)"
check "VITE_APP_VERSION"     has 'export VITE_APP_VERSION="\$\{VITE_APP_VERSION:-\$SHA\}"'
FIRST="$(awk '/aws s3 sync/ && !d {p=1} p {print} p && !/\\$/ {exit}' <<<"$OUT")"
check "first sync no delete" bash -c '! grep -q -- --delete <<<"$0"' "$FIRST"
check "first sync has excludes" grep -q -- '--exclude meta.json' <<<"$FIRST"
check "default no S3 delete" hasnt '[-][-]delete'
check "aws sync image digest" has 'amazon/aws-cli:2.43.7@sha256:7c55c4b0a46756763006bc78766dcbcbb30f1642f26a5ec73b31af255bff12bd'
OUT="$(render --set source=front --set prune=true)"
CPN="$(grep -n "aws s3 cp index.html" <<<"$OUT" | cut -d: -f1)"
PRN="$(grep -n -- "--delete" <<<"$OUT" | tail -1 | cut -d: -f1)"
check "prune after cp"       test "$PRN" -gt "$CPN"
OUT="$(render --set source=front --set cloud=gcp --set tokenAudience=p.svc.id.goog --set prune=true)"
check "gcs prune"            has 'delete-unmatched'
check "gcp sync image digest" has 'google/cloud-sdk:595.0.0-alpine@sha256:d023d877b0c9dca91ca95c45ed72e2c504a2598b9deb737594eb942b7f075277'
OUT="$(render --set source=front)"
base="$(jobname --set source=front)"
check "buildCommand changes name" test "$base" != "$(jobname --set source=front --set buildCommand=x)"
check "image changes name"  test "$base" != "$(jobname --set source=front --set image=n:1)"
check "cloud changes name"  test "$base" != "$(jobname --set source=front --set cloud=gcp --set tokenAudience=a)"
check "ttl on hook"          has ttlSecondsAfterFinished
OUT="$(render --set source=front --set asHook=false)"
check "no ttl without hook"  hasnt ttlSecondsAfterFinished

echo "== gzip =="
OUT="$(render --set source=front)"
check "gzip in build"        has 'gzip -9 -n'
check "gzip skips root index" has "! -path ./index.html"
check "s3 gzip encoding"     has 'content-encoding gzip'
GZN="$(grep -n -- 'content-encoding gzip' <<<"$OUT" | head -1 | cut -d: -f1)"
CPN="$(grep -n "aws s3 cp index.html" <<<"$OUT" | cut -d: -f1)"
check "gzip before index"    test "$GZN" -lt "$CPN"
check "gzip changes name"    test "$(jobname --set source=front)" != "$(jobname --set source=front --set gzip=false)"
OUT="$(render --set source=front --set cloud=gcp --set tokenAudience=p.svc.id.goog)"
check "gcs gzip encoding"    has 'content-encoding=gzip'
OUT="$(render --set source=front --set gzip=false)"
check "gzip off"             hasnt 'gzip -9|content-encoding'
OUT="$(render --set source=front --set cloud=gcp --set tokenAudience=p.svc.id.goog --set gzip=false)"
check "gcs gzip off"         hasnt 'content-encoding'
OUT="$(render --set source=front)"
check "gzip failure exits"   has 'mv "\$f.gz" "\$f" \|\| exit 1'
OUT="$(render --set source=front --set prune=true)"
check "s3 prune no reupload" has '[-][-]delete [-][-]size-only'
OUT="$(render --set source=front --set cloud=gcp --set tokenAudience=p.svc.id.goog --set prune=true)"
check "gcs prune no reupload" has 'delete-unmatched-destination-objects [-][-]no-clobber'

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
