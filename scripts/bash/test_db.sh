#!/usr/bin/env bash
# Runs the tests that need Postgres against the local database in .env.local, never the one in .env.
set -euo pipefail

set -a
. ./.env.local
set +a
export FLEXPRICE_TEST_POSTGRES_HOST=$FLEXPRICE_POSTGRES_HOST
export FLEXPRICE_TEST_POSTGRES_PORT=$FLEXPRICE_POSTGRES_PORT
export FLEXPRICE_TEST_POSTGRES_USER=$FLEXPRICE_POSTGRES_USER
export FLEXPRICE_TEST_POSTGRES_PASSWORD=$FLEXPRICE_POSTGRES_PASSWORD
export FLEXPRICE_TEST_POSTGRES_DBNAME=$FLEXPRICE_POSTGRES_DBNAME
export FLEXPRICE_TEST_POSTGRES_SSLMODE=$FLEXPRICE_POSTGRES_SSLMODE
export FLEXPRICE_TEST_POSTGRES_DSN="postgres://$FLEXPRICE_POSTGRES_USER:$FLEXPRICE_POSTGRES_PASSWORD@$FLEXPRICE_POSTGRES_HOST:$FLEXPRICE_POSTGRES_PORT/$FLEXPRICE_POSTGRES_DBNAME?sslmode=disable"

packages=$(git grep -lE '^//go:build pgintegration|FLEXPRICE_TEST_POSTGRES_' -- 'internal/*_test.go' | xargs -n1 dirname | sort -u | sed 's#^#./#')
# A cached pass says nothing about a database that has changed since.
# shellcheck disable=SC2086
go test -count=1 -tags pgintegration $packages
