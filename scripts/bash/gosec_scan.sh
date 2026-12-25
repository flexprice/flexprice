#!/usr/bin/env bash
# Fails on high-severity, high-confidence gosec findings, in the packages changed since the merge base with the given
# ref, or in every package when no ref is given.
set -euo pipefail

# A list of our own, because gosec's -exclude-dir=ent is a pattern that also drops internal/httpclient, payments and
# every other path with those letters in it.
hand_written() {
	local directory
	while read -r directory; do
		case "$directory" in
		ent/schema | ent/schema/*) echo "$directory" ;;
		ent | ent/* | api/custom | api/custom/* | api/go | api/go/*) ;;
		*/testdata/*) ;;
		*) echo "$directory" ;;
		esac
	done
}

base=${1:-}
# A new scanner version or new settings can find something in code nobody touched.
if [ -n "$base" ] && ! git diff --quiet "$(git merge-base "$base" HEAD)" -- scripts/bash/gosec_scan.sh .github/workflows/sast.yml; then
	base=
fi

if [ -n "$base" ]; then
	# On its own line, so that a package that cannot be loaded stops the scan.
	changed=$(scripts/bash/changed_packages.sh "$base")
	directories=$(while read -r module package; do
		[ -z "$package" ] || realpath --relative-to=. "$module/$package"
	done <<<"$changed" | hand_written)
else
	directories=$(git ls-files -- '*.go' | xargs -n1 dirname | sort -u | hand_written)
fi
if [ -z "$directories" ]; then
	echo "no hand-written Go packages changed"
	exit
fi

echo "scanning $(wc -l <<<"$directories") packages"
# In a nested module gosec finds no files, and passes, unless the path is absolute. At full concurrency the scan
# outgrew the CI runner's memory.
sed "s#^#$PWD/#" <<<"$directories" |
	GOMEMLIMIT=12GiB xargs gosec -severity high -confidence high -concurrency=2 -fmt text
