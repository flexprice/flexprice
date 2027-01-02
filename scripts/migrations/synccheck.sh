#!/usr/bin/env bash
# Does the migration set give the code everything it needs?
#
#   A = migrations only            (what a deployment will look like)
#   B = migrations + Ent           (what the code actually needs)
#
# Fingerprints catch missing migrations. A second Ent pass catches recurring
# DDL that leaves the same fingerprint but blocks migration generation.
#
# Ent is used here purely as an oracle for the desired schema. It is not the
# deploy mechanism.
set -euo pipefail

PGHOST_="${PGHOST_:-localhost}"; PGPORT_="${PGPORT_:-5432}"
PGUSER_="${PGUSER_:-flexprice}"; PGPASS_="${PGPASS_:-flexprice123}"
DIR="${1:-migrations/versioned/postgres}"
# Password via PGPASSWORD only — never in argv.
BASE="postgres://$PGUSER_@$PGHOST_:$PGPORT_"
export PGPASSWORD="$PGPASS_"

for db in sync_a sync_b; do
  psql "$BASE/postgres?sslmode=disable" -q -c "DROP DATABASE IF EXISTS $db;" \
                                        -c "CREATE DATABASE $db;" >/dev/null
done

for db in sync_a sync_b; do
  DATABASE_URL="$BASE/$db?sslmode=disable" dbmate --migrations-dir "$DIR" --no-dump-schema up >/dev/null
done

run_ent() {
  FLEXPRICE_POSTGRES_HOST="$PGHOST_" FLEXPRICE_POSTGRES_PORT="$PGPORT_" \
  FLEXPRICE_POSTGRES_USER="$PGUSER_" FLEXPRICE_POSTGRES_PASSWORD="$PGPASS_" \
  FLEXPRICE_POSTGRES_DBNAME="sync_b" FLEXPRICE_POSTGRES_SSLMODE="disable" \
  FLEXPRICE_MIGRATE_UNSAFE=1 \
    go run ./cmd/migrate postgres --allow-index-changes "$@"
}

run_ent >/dev/null

A="$(mktemp)"; B="$(mktemp)"
trap 'rm -f "$A" "$B"' EXIT
psql -X -q "$BASE/sync_a?sslmode=disable" -f scripts/migrations/fingerprint.sql > "$A"
psql -X -q "$BASE/sync_b?sslmode=disable" -f scripts/migrations/fingerprint.sql > "$B"

if ! diff -q "$A" "$B" >/dev/null; then
  echo "sync check: FAIL — the Ent schema needs changes no migration provides:" >&2
  diff "$A" "$B" | grep '^[<>]' | head -20 >&2
  exit 1
fi

# PostgreSQL can rewrite a partial index predicate without changing its meaning.
# After applying Ent, even those indexes must round-trip without another rebuild.
residue="$(run_ent --dry-run)"
if [[ "$residue" =~ [^[:space:]] ]]; then
  echo "sync check: FAIL — Ent still proposes changes after applying its own schema:" >&2
  printf '%s\n' "$residue" >&2
  echo "For recurring index changes, run 'make migrate-generate name=check_predicates' to see the PostgreSQL predicates to use in ent/schema/." >&2
  exit 1
fi

echo "sync check: OK — migrations cover the Ent schema and Ent proposes no further changes"
