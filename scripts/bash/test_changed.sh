#!/usr/bin/env bash
# go test -race for every package with a Go file changed since the merge base
# with the given ref (default origin/develop), run from the Go module that owns
# the package.
set -euo pipefail

packages=$("$(dirname "$0")/changed_packages.sh" "${1:-origin/develop}")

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
