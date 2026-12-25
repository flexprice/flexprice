#!/usr/bin/env bash
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
vettool="$PWD/tools/bin/flexlint"
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
export GOWORK=off

check_revision() {
    local revision=$1 rule=$2 file=$3 expected=$4
    local snapshot actual
    snapshot=$(mktemp -d "$scratch/tree.XXXXXXXX")
    git archive "$revision" go.mod go.sum internal ent | tar -x -C "$snapshot"
    (
        cd "$snapshot"
        # An excluded or deleted file cannot prove that a correction worked.
        go list -mod=readonly -f '{{range .GoFiles}}{{println .}}{{end}}{{range .TestGoFiles}}{{println .}}{{end}}' "./${file%/*}" |
            grep -Fx -- "${file##*/}" >/dev/null || {
                echo "$revision does not build $file" >&2
                exit 1
            }
        go vet -mod=readonly -json -vettool="$vettool" "./${file%/*}" > "$scratch/vet.json"
    )
    actual=$(jq -cs --arg prefix "$rule: " --arg file "$snapshot/$file:" '
        [.[] | .[] | .codelint // [] |
            if type == "object" then error(.error) else .[] end |
            select(.message | ltrimstr("warning: ") | startswith($prefix)) |
            select(.posn | startswith($file)) |
            .posn | ltrimstr($file) | split(":")[0] | tonumber
        ] | sort
    ' "$scratch/vet.json")
    printf '  %s %s %s lines %s\n' "$revision" "$rule" "$file" "$actual"
    if [[ $actual != "$expected" ]]; then
        echo "Expected $rule on lines $expected" >&2
        exit 1
    fi
    rm -rf "$snapshot"
}

replay() {
    local pr=$1 rule=$2 fix=$3 file=$4 lines=$5
    echo "PR #$pr"
    check_revision "$fix^" "$rule" "$file" "$lines"
    check_revision "$fix" "$rule" "$file" '[]'
}

replay 3410 CL012 a0735e542 internal/api/dto/usage_analytics.go '[54]'
replay 3779 CL012 f9f8f2fe4 internal/types/payment_matching.go '[75]'
replay 3300 CL013 8af0ee299 internal/domain/customerdeletion/model.go '[109,115,137,138]'
replay 3621 CL014 e22d6be14 ent/schema/journal_entry.go '[116]'
replay 3593 CL015 b1e60b78a internal/ee/service/creditnote_test.go '[517,541,696]'
replay 3824 CL016 91c01ff94 internal/temporal/workflows/bank_statement_classification_workflow_test.go '[36]'
