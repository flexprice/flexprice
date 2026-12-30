#!/usr/bin/env bash
# Every path an AGENTS.md, a docs/map card or a skill's SKILL.md names must
# exist, so the map agents navigate by cannot drift from the tree. Covered
# forms: backticked repo paths, brace groups such as
# `internal/ee/service/{admin,revenue}/`, bare filenames (resolved against the
# document's directory, then anywhere in the tree), `<path>.go:Symbol` (the file
# must declare the symbol), and relative Markdown links (resolved against the
# document's directory only). A skill is also picked by its frontmatter, so that
# must name the skill after its directory and carry a description.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

agent_docs() {
  git ls-files '*AGENTS.md' 'AGENTS.md' 'docs/map/*.md' '.agents/skills/*/SKILL.md'
}

# Every tracked top-level directory, so a reference under any of them is
# checked and a new directory needs no edit here.
top_dirs=$(git ls-files | awk -F/ 'NF > 1 { print $1 }' | sort -u | sed 's/\./\\./g' | paste -sd '|' -)
# Every extension a tracked file has, so a bare `name.ext` of any kind the
# repository uses is checked.
file_exts=$(git ls-files | sed -nE 's/.*\.([A-Za-z0-9]+)$/\1/p' | grep -vE '^[0-9]+$' | sort -u | paste -sd '|' -)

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
  { grep -oE '\]\([A-Za-z0-9_./#-]+( "[^"]*")?\)' "$doc" || true; } | sed -E 's/^\]\(//; s/( "[^"]*")?\)$//; s/#.*$//' | grep -v '^$' | sed 's/^/link\t/' || true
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

# declares is true when a Go file declares the name at top level: a function, a
# method, or a type, var or const, alone, in a `First, Second` list or inside a
# parenthesised block. Block comments are skipped.
declares() {
  awk -v symbol="$2" '
    function names(text,   list, count, i) {
      if (!match(text, /^[A-Za-z_][A-Za-z0-9_]*(, [A-Za-z_][A-Za-z0-9_]*)*/)) return
      count = split(substr(text, 1, RLENGTH), list, ", ")
      for (i = 1; i <= count; i++) if (list[i] == symbol) found = 1
    }
    comment { if (/\*\//) comment = 0; next }
    /^[ \t]*\/\*/ { if (!/\*\//) comment = 1; next }
    /^(type|var|const) \($/ { block = 1; next }
    /^\)/ { block = 0 }
    block && /^\t[A-Za-z_]/ { names(substr($0, 2)) }
    sub(/^func (\([^)]*\) )?/, "") || sub(/^(type|var|const) /, "") { names($0) }
    END { exit !found }' "$1"
}

missing_symbols() {
  local doc file symbol
  while IFS= read -r doc; do
    { grep -oE '`[A-Za-z0-9_./-]+\.go:[^`]+`' "$doc" || true; } | tr -d '`' | sort -u |
      while IFS=: read -r file symbol; do
        if [ ! -f "$file" ]; then
          echo "$doc: \`$file:$symbol\` names a file that does not exist"
        elif [[ $symbol =~ ^[0-9] ]]; then
          echo "$doc: \`$file:$symbol\` cites a line number; name the symbol instead"
        elif [[ ! $symbol =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]]; then
          echo "$doc: \`$file:$symbol\` is not a single name; cite one function, method, type, var or const"
        elif ! declares "$file" "$symbol"; then
          echo "$doc: \`$file\` does not declare \`$symbol\`"
        fi
      done
  done < <(agent_docs)
}

# frontmatter_of prints the lines between the opening and closing `---` of a
# skill file, or nothing when either fence is missing. One awk pass over the
# file: under pipefail, a reader that quits early (grep -q, sed q) can close
# the pipe before its writer finishes and fail a valid file.
frontmatter_of() {
  awk 'NR == 1 { if ($0 != "---") exit; next }
       /^---$/ { closed = 1; exit }
       { lines[++n] = $0 }
       END { if (closed) for (i = 1; i <= n; i++) print lines[i] }' "$1"
}

# field_of prints the value of a top-level frontmatter key: the text inside
# its double or single quotes when quoted, the indented lines that follow a
# block indicator (`|`, `>-`) joined with spaces, otherwise the plain scalar
# with any trailing ` # comment` removed. Empty when the key is absent or has
# no value.
field_of() {
  printf '%s\n' "$1" | awk -v key="$2" -v sq="'" -v dq='"' '
    block {
      if ($0 ~ /^[ \t]*$/) next
      if ($0 ~ /^[ \t]+[^ \t]/) {
        sub(/^[ \t]+/, "")
        sub(/[ \t]+$/, "")
        value = value (value == "" ? "" : " ") $0
        next
      }
      block = 0
    }
    found || index($0, key ":") != 1 { next }
    {
      found = 1
      value = substr($0, length(key) + 2)
      sub(/^[ \t]+/, "", value)
      quote = substr(value, 1, 1)
      if (quote == dq || quote == sq) {
        value = substr(value, 2)
        close_at = index(value, quote)
        if (close_at) value = substr(value, 1, close_at - 1)
      } else if (value ~ /^[|>][-+0-9]*([ \t]+#.*)?$/) {
        value = ""
        block = 1
      } else {
        sub(/(^|[ \t]+)#.*$/, "", value)
      }
      sub(/[ \t]+$/, "", value)
    }
    END { if (found) print value }'
}

bad_skill_frontmatter() {
  local skill dir name frontmatter
  while IFS= read -r skill; do
    dir=$(basename "$(dirname "$skill")")
    frontmatter=$(frontmatter_of "$skill")
    if [ -z "$frontmatter" ]; then
      echo "$skill: no frontmatter; a skill starts with --- name: ... description: ... --- on its own lines"
      continue
    fi
    name=$(field_of "$frontmatter" name)
    [ "$name" = "$dir" ] || echo "$skill: frontmatter name \`$name\` is not the directory name \`$dir\`"
    [ -n "$(field_of "$frontmatter" description)" ] || echo "$skill: frontmatter has no description"
  done < <(git ls-files '.agents/skills/*/SKILL.md')
}

missing="$(missing_paths; missing_symbols; bad_skill_frontmatter)"
if [ -n "$missing" ]; then
  echo "$missing"
  echo "Fix the path or the document; agents follow these literally."
  exit 1
fi
echo "agent docs name real paths and symbols"
