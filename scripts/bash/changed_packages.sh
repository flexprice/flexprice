#!/usr/bin/env bash
# Prints one "module package" pair for every package with a Go file changed
# since the merge base with the given ref (default origin/develop). The repo has
# nested modules (tools/lint, internal/ee/e2eprobe), and the root module cannot
# load their packages.
set -euo pipefail

base=${1:-origin/develop}
merge_base=$(git merge-base "$base" HEAD)

changed_go_files() {
	git -c core.quotePath=false diff --name-only --no-renames "$merge_base" -- '*.go'
	git -c core.quotePath=false ls-files --others --exclude-standard -- '*.go'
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
# has files under the active build tags. A package with no Go files left, or
# whose only files carry a tag such as //go:build published, is skipped. Any
# other loading error (a malformed constraint, a bad package clause) stops the
# run, so a broken file is never mistaken for an excluded one.
has_buildable_go() {
	local module=$1 pkg=$2 result
	# -e puts loading errors in .Error, so stderr carries only download notices,
	# or the diagnostic when go itself cannot run (a malformed go.mod, no toolchain).
	result=$(cd "$module" && go list -e -f '{{if .Error}}error: {{.Error.Err}}{{else if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles}}yes{{end}}' "$pkg") || {
		echo "changed_packages: go list failed for $pkg in $module" >&2
		exit 1
	}
	case "$result" in
	yes) return 0 ;;
	"" | *"no Go files in"* | *"build constraints exclude all Go files"*) return 1 ;;
	*)
		echo "changed_packages: cannot load $pkg in $module: $result" >&2
		exit 1
		;;
	esac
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
