#!/usr/bin/env bash
# Every path an AGENTS.md or a skill's SKILL.md names must exist, so the map
# agents navigate by cannot drift from the tree. Covered forms: backticked repo
# paths, brace groups such as `internal/ee/service/{admin,revenue}/`, bare
# filenames (resolved against the document's directory, then anywhere in the
# tree), and relative Markdown links (resolved against the document's directory
# only). A skill is also picked by its frontmatter, so that must name the skill
# after its directory and carry a description.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

agent_docs() {
  git ls-files '*AGENTS.md' 'AGENTS.md' '.agents/skills/*/SKILL.md'
}

top_dirs='cmd|internal|ent|docs|tools|scripts|api|migrations|\.github|\.agents|\.claude|\.cursor|integration-testing-suite'
file_exts='go|md|mdc|sql|yaml|yml|json|sh|toml|mod|sum|local|example'

# expand_braces prints every combination of the {a,b} groups in a path, or the
# path itself when it has none.
expand_braces() {
  local path=$1
  if [[ $path != *\{*\}* ]]; then
    printf '%s\n' "$path"
    return
  fi
  local prefix=${path%%\{*} rest=${path#*\{}
  local inner=${rest%%\}*} suffix=${rest#*\}}
  printf '%s\n' "$inner" | tr ',' '\n' | while IFS= read -r alt; do
    expand_braces "$prefix$alt$suffix"
  done
}

# candidates prints every path-like reference in a document as "<kind>\t<path>",
# where kind is "path" for a backticked reference and "link" for a Markdown link.
candidates() {
  local doc=$1
  { grep -oE '`('"$top_dirs"')/[A-Za-z0-9_.{},/*-]*`' "$doc" || true; } | tr -d '`' | sed 's/^/path\t/'
  { grep -oE '`\.?[A-Za-z0-9_-]+\.('"$file_exts"')`' "$doc" || true; } | tr -d '`' | sed 's/^/path\t/'
  # The character class has no colon, so http:// and https:// links never match.
  { grep -oE '\]\([A-Za-z0-9_./#-]+\)' "$doc" || true; } | sed -E 's/^\]\(//; s/\)$//; s/#.*$//' | grep -v '^$' | sed 's/^/link\t/' || true
}

# resolves is true when the reference names something in the tree. A link is
# what a reader clicks, so it resolves only from the document's directory. A
# bare filename is shorthand for a file the surrounding text locates, so it
# may live anywhere in the tree; a typo still fails.
resolves() {
  local kind=$1 doc_dir=$2 path=$3 base
  # A glob or "..." names a directory; check the part before the first one.
  base=${path%%\**}; base=${base%%...*}; base=${base%/}
  [ -z "$base" ] && return 0
  if [ "$kind" = link ]; then
    [ -e "$doc_dir/$base" ]
    return
  fi
  [ -e "$base" ] && return 0
  [ -e "$doc_dir/$base" ] && return 0
  [[ $base != */* ]] && git ls-files -- "*/$base" | grep -q .
}

missing_paths() {
  local doc doc_dir kind path expanded
  while IFS= read -r doc; do
    doc_dir=$(dirname "$doc")
    candidates "$doc" | sort -u | while IFS=$'\t' read -r kind path; do
      expand_braces "$path" | while IFS= read -r expanded; do
        resolves "$kind" "$doc_dir" "$expanded" || echo "$doc: \`$path\` does not exist"
      done
    done
  done < <(agent_docs)
}

# frontmatter_of prints the lines between the opening and closing `---` of a
# skill file, or nothing when the file does not start with one.
frontmatter_of() {
  [ "$(head -n 1 "$1")" = "---" ] || return 0
  sed -n '2,/^---$/p' "$1" | sed '$d'
}

bad_skill_frontmatter() {
  local skill dir name frontmatter
  while IFS= read -r skill; do
    dir=$(basename "$(dirname "$skill")")
    frontmatter=$(frontmatter_of "$skill")
    if [ -z "$frontmatter" ]; then
      echo "$skill: no frontmatter; a skill starts with --- name: ... description: ... ---"
      continue
    fi
    name=$(printf '%s\n' "$frontmatter" | sed -n 's/^name: *"\{0,1\}\([^"]*\)"\{0,1\} *$/\1/p' | head -n 1)
    [ "$name" = "$dir" ] || echo "$skill: frontmatter name \`$name\` is not the directory name \`$dir\`"
    printf '%s\n' "$frontmatter" | grep -qE '^description: *[^ ]' || echo "$skill: frontmatter has no description"
  done < <(git ls-files '.agents/skills/*/SKILL.md')
}

missing="$(missing_paths; bad_skill_frontmatter)"
if [ -n "$missing" ]; then
  echo "$missing"
  echo "Fix the path or the document; agents follow these literally."
  exit 1
fi
echo "agent docs name real paths"
