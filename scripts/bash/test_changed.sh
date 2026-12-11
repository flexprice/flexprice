#!/usr/bin/env bash
# go test -race for every package with a Go file changed since the merge base
# with the given ref (default origin/develop), run from the Go module that owns
# the package. The repo has nested modules (tools/lint, internal/ee/e2eprobe),
# and the root module cannot test their packages.
set -euo pipefail

base=${1:-origin/develop}
merge_base=$(git merge-base "$base" HEAD)

changed_go_files() {
	git diff --name-only "$merge_base" -- '*.go'
	git ls-files --others --exclude-standard -- '*.go'
}

# module_of prints the directory holding the go.mod that owns a path.
module_of() {
	local dir=$1
	while [ "$dir" != "." ] && [ ! -f "$dir/go.mod" ]; do
		dir=$(dirname "$dir")
	done
	echo "$dir"
}

# One "module package" pair per changed package; fixtures under testdata are
# not packages, and a directory left with no Go files is not one either.
packages=$(
	changed_go_files | { grep -v '/testdata/' || true; } | while read -r file; do
		dirname "$file"
	done | sort -u | while read -r dir; do
		ls "$dir"/*.go >/dev/null 2>&1 || continue
		module=$(module_of "$dir")
		relative=${dir#"$module"}
		echo "$module ./${relative#/}"
	done
)

if [ -z "$packages" ]; then
	echo "no Go packages changed"
	exit 0
fi

status=0
while read -r module pkgs; do
	echo "go test -race $pkgs  (module $module)"
	(cd "$module" && go test -race $pkgs) || status=1
done < <(echo "$packages" | awk '{pkgs[$1] = pkgs[$1] " " $2} END {for (m in pkgs) print m pkgs[m]}')
exit $status
