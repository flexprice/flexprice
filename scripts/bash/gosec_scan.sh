#!/usr/bin/env bash
# Fails on high-severity, high-confidence gosec findings, in the packages changed since the merge base with the given
# ref, or in every package when no ref is given.
set -euo pipefail

scan() {
	# At full concurrency the scan outgrew the CI runner's memory.
	GOMEMLIMIT=12GiB gosec -severity high -confidence high -concurrency=2 -fmt text "$@"
}

scan_everything() {
	# api/custom does not compile without generated types, and api/go and ent outside ent/schema are generated.
	scan -exclude-dir=api/custom -exclude-dir=api/go -exclude-dir=ent ./...
	scan ./ent/schema/...
}

base=${1:-}
if [ -z "$base" ]; then
	scan_everything
	exit
fi

# A new scanner version or new settings can find something in code nobody touched.
if ! git diff --quiet "$(git merge-base "$base" HEAD)" -- scripts/bash/gosec_scan.sh .github/workflows/sast.yml; then
	scan_everything
	exit
fi

packages=()
changed=$(scripts/bash/changed_packages.sh "$base")
while read -r module package; do
	[ -n "$package" ] || continue
	directory=./$(realpath --relative-to=. "$module/$package")
	case "$directory" in
	./ent/schema) packages+=("$directory") ;;
	./ent | ./ent/* | ./api/custom | ./api/custom/* | ./api/go | ./api/go/*) ;;
	*) packages+=("$directory") ;;
	esac
done <<<"$changed"

if [ "${#packages[@]}" -eq 0 ]; then
	echo "no hand-written Go packages changed"
	exit
fi
printf 'scanning %s\n' "${packages[@]}"
scan "${packages[@]}"
