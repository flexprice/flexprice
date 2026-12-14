#!/usr/bin/env bash
# Fails when a handwritten Go file that is already over the limit grows in
# this branch. AGENTS.md: subscription.go and invoice.go are already too long,
# and new behaviour goes in a file named for its concern. Shrinking, or growing
# while still under the limit, is fine; tests and generated code are not judged.
set -euo pipefail

base=${1:-origin/develop}
limit=${FILE_GROWTH_LIMIT:-2000}
merge_base=$(git merge-base "$base" HEAD)

# judged prints the paths this check applies to: handwritten, non-test Go.
judged() {
	grep -E '\.go$' | grep -Ev '_test\.go$' | grep -Ev '^(ent/|api/|docs/)' | grep -Ev '(^|/)testdata/' || true
}

# A path absent at the base (a new file) counts as 0 lines. Tested explicitly
# rather than with `|| echo 0`, which under pipefail would print a second 0.
lines_at_base() {
	if git cat-file -e "$merge_base:$1" 2>/dev/null; then
		git show "$merge_base:$1" | wc -l | tr -d ' '
	else
		echo 0
	fi
}

lines_now() {
	if [ -f "$1" ]; then wc -l < "$1" | tr -d ' '; else echo 0; fi
}

status=0
report() {
	local path=$1 before=$2 after=$3
	echo "check-file-growth: $path is $after lines (limit $limit) and grew from $before; new behaviour goes in a file named for its concern (AGENTS.md, A note from the maintainers)"
	status=1
}

# Committed changes: renames keep their old path as the base, so a moved file
# is compared with itself.
while IFS=$'\t' read -r kind old new; do
	[ -n "$kind" ] || continue
	case "$kind" in
	R*) path=$new; base_path=$old ;;
	*)  path=$old; base_path=$old ;;
	esac
	echo "$path" | judged | grep -q . || continue
	before=$(lines_at_base "$base_path")
	after=$(lines_now "$path")
	if [ "$after" -gt "$limit" ] && [ "$after" -gt "$before" ]; then
		report "$path" "$before" "$after"
	fi
done < <(git diff --name-status -M --diff-filter=AMR "$merge_base" -- '*.go')

# Untracked files: a brand-new file over the limit is the same problem.
while read -r path; do
	[ -n "$path" ] || continue
	echo "$path" | judged | grep -q . || continue
	after=$(lines_now "$path")
	if [ "$after" -gt "$limit" ]; then
		report "$path" 0 "$after"
	fi
done < <(git ls-files --others --exclude-standard -- '*.go')

exit $status
