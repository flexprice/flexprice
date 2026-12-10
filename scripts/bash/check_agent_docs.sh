#!/usr/bin/env bash
# Every path an AGENTS.md names must exist, so the map agents navigate by
# cannot drift from the tree. Covered forms: backticked repo paths, brace
# groups such as `internal/ee/service/{admin,revenue}/`, bare filenames
# (resolved against the document's directory, then the repo root), and
# relative Markdown link targets.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

top_dirs='cmd|internal|ent|docs|tools|scripts|api|migrations|\.github|\.agents|\.claude|\.cursor|integration-testing-suite'

# expand_braces prints each alternative of one {a,b} group, or the path itself.
expand_braces() {
  local path=$1
  if [[ $path != *\{*\}* ]]; then
    printf '%s\n' "$path"
    return
  fi
  local prefix=${path%%\{*} rest=${path#*\{} suffix
  local inner=${rest%%\}*}
  suffix=${rest#*\}}
  local IFS=','
  for alt in $inner; do
    printf '%s%s%s\n' "$prefix" "$alt" "$suffix"
  done
}

# candidates prints every path-like reference in a document, one per line.
candidates() {
  local doc=$1
  grep -oE '`('"$top_dirs"')/[A-Za-z0-9_.{},/*-]*`' "$doc" | tr -d '`' || true
  grep -oE '`\.?[A-Za-z0-9_-]+\.(go|md|mdc|sql|yaml|yml|json|sh|local|example)`' "$doc" | tr -d '`' || true
  grep -oE '\]\([A-Za-z0-9_./-]+\)' "$doc" | sed -E 's/^\]\(//; s/\)$//; s/#.*$//' | grep -v '^http' || true
}

# resolves is true when the reference names something in the tree. A bare
# filename is shorthand for a file the surrounding text locates, so it may
# live anywhere in the tree; a typo still fails.
resolves() {
  local doc_dir=$1 path=$2 base
  # A glob or "..." names a directory; check the part before the first one.
  base=${path%%\**}; base=${base%%...*}; base=${base%/}
  [ -z "$base" ] && return 0
  [ -e "$base" ] && return 0
  [ -e "$doc_dir/$base" ] && return 0
  [[ $base != */* ]] && git ls-files -- "*/$base" | grep -q .
}

missing_paths() {
  local doc doc_dir path expanded
  while IFS= read -r doc; do
    doc_dir=$(dirname "$doc")
    candidates "$doc" | sort -u | while IFS= read -r path; do
      expand_braces "$path" | while IFS= read -r expanded; do
        resolves "$doc_dir" "$expanded" || echo "$doc: \`$path\` does not exist"
      done
    done
  done < <(git ls-files '*AGENTS.md' 'AGENTS.md')
}

missing="$(missing_paths)"
if [ -n "$missing" ]; then
  echo "$missing"
  echo "Fix the path or the document; agents follow these literally."
  exit 1
fi
echo "agent docs name real paths"
