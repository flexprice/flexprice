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

# has_buildable_go asks Go, from the owning module, whether the package still
# has files under the active build tags; a deleted package or one whose only
# files carry a tag such as //go:build published is skipped, not failed.
has_buildable_go() {
	local module=$1 pkg=$2
	[ -n "$(cd "$module" && go list -e -f '{{if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles}}yes{{end}}' "$pkg" 2>/dev/null)" ]
}

# package_dir_of maps a changed file to the package whose tests cover it: its
# own directory, or for a fixture under testdata the analyzer that owns it.
package_dir_of() {
	local file=$1
	case "$file" in
	*/testdata/*) echo "${file%%/testdata/*}" ;;
	*) dirname "$file" ;;
	esac
}

# One "module package" pair per changed package.
packages=$(
	changed_go_files | while read -r file; do
		package_dir_of "$file"
	done | sort -u | while read -r dir; do
		[ -d "$dir" ] || continue
		module=$(module_of "$dir")
		relative=${dir#"$module"}
		pkg=./${relative#/}
		has_buildable_go "$module" "$pkg" || continue
		echo "$module $pkg"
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
