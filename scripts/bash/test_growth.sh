#!/usr/bin/env bash
# Reports the tests a branch adds, less the ones it removes, since the merge base with the given ref (default
# origin/develop). When it adds many, asks for the ones that do not meet the bar in AGENTS.md "Tests" to go. It never
# fails a build.
set -euo pipefail

max_cases=10
max_lines=200

base=${1:-origin/develop}
merge_base=$(git merge-base "$base" HEAD)

# A case is a Test function, a named table row or a literal subtest.
read -r cases lines < <(
	{
		git diff --no-color --no-ext-diff -U0 "$merge_base" -- '*_test.go'
		git ls-files --others --exclude-standard -z -- '*_test.go' | xargs -0 -r sed 's/^/+/'
	} | awk '
		/^(\+\+\+|---) / { next }
		/^\+/ { sign = 1 }
		/^-/ { sign = -1 }
		!/^[+-]/ { next }
		{ lines += sign }
		/^.[ \t]*func (\([^)]*\) )?Test[A-Z_]/ || /^.[ \t]*(\{ *)?(name|desc): *["`]/ || /^.[ \t]*\{ *["`][^"`]+["`],/ || /^.*\.Run\("/ { cases += sign }
		END { print cases + 0, lines + 0 }
	'
)

printf 'tests on this branch, net: %+d cases, %+d lines\n' "$cases" "$lines"
if [ "$cases" -lt "$max_cases" ] && [ "$lines" -lt "$max_lines" ]; then
	exit 0
fi

message='this is a lot of new tests. For each one: which mistake would a customer notice, would we hotfix it, and does nothing else catch it? Delete the ones without three good answers (AGENTS.md "Tests") and list the rest under "Tests kept" in the pull request.'
if [ -n "${GITHUB_ACTIONS:-}" ]; then
	echo "::warning title=Test growth (${cases} cases, ${lines} lines)::${message}"
else
	echo "warning: ${message}"
fi
