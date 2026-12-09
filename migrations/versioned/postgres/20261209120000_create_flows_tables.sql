-- migrate:up
SET lock_timeout = '3s';
SET statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS "flows" ("id" character varying(50) NOT NULL, "tenant_id" character varying(50) NOT NULL, "status" character varying(20) NOT NULL DEFAULT 'published', "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, "created_by" character varying NULL, "updated_by" character varying NULL, "environment_id" character varying(50) NULL DEFAULT '', "lookup_key" character varying(255) NOT NULL, "name" character varying(255) NOT NULL, "current_version_id" character varying(50) NULL, PRIMARY KEY ("id"));

CREATE TABLE IF NOT EXISTS "flow_versions" ("id" character varying(50) NOT NULL, "tenant_id" character varying(50) NOT NULL, "status" character varying(20) NOT NULL DEFAULT 'published', "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, "created_by" character varying NULL, "updated_by" character varying NULL, "environment_id" character varying(50) NULL DEFAULT '', "flow_id" character varying(50) NOT NULL, "version" bigint NOT NULL, "schema_version" bigint NOT NULL, "definition" jsonb NOT NULL, PRIMARY KEY ("id"));

CREATE TABLE IF NOT EXISTS "flow_runs" ("id" character varying(50) NOT NULL, "tenant_id" character varying(50) NOT NULL, "status" character varying(20) NOT NULL DEFAULT 'published', "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, "created_by" character varying NULL, "updated_by" character varying NULL, "environment_id" character varying(50) NULL DEFAULT '', "flow_id" character varying(50) NOT NULL, "flow_version_id" character varying(50) NOT NULL, "idempotency_key" character varying(255) NOT NULL, "request_hash" character varying(64) NOT NULL, "input" jsonb NULL, "concurrency_value" character varying(255) NULL DEFAULT '', "run_status" character varying(20) NOT NULL DEFAULT 'queued', "output" jsonb NULL, "step_state" jsonb NULL, "failed_step_id" character varying(50) NULL, "failure_reason" character varying(100) NULL, "failure_message" text NULL, "temporal_workflow_id" character varying(255) NOT NULL, "temporal_run_id" character varying(255) NULL, "started_at" timestamptz NULL, "completed_at" timestamptz NULL, PRIMARY KEY ("id"));

CREATE UNIQUE INDEX IF NOT EXISTS "idx_flows_tenant_env_lookup_key_published" ON "flows" ("tenant_id", "environment_id", "lookup_key") WHERE (((status)::text = 'published'::text) AND (lookup_key IS NOT NULL) AND ((lookup_key)::text <> ''::text));

CREATE INDEX IF NOT EXISTS "idx_flows_tenant_env_status_created" ON "flows" ("tenant_id", "environment_id", "status", "created_at");

CREATE UNIQUE INDEX IF NOT EXISTS "idx_flow_versions_flow_version_unique" ON "flow_versions" ("flow_id", "version");

CREATE UNIQUE INDEX IF NOT EXISTS "idx_flow_runs_flow_idempotency_key_unique" ON "flow_runs" ("flow_id", "idempotency_key");

CREATE INDEX IF NOT EXISTS "idx_flow_runs_tenant_env_flow_created" ON "flow_runs" ("tenant_id", "environment_id", "flow_id", "created_at");

CREATE INDEX IF NOT EXISTS "idx_flow_runs_tenant_env_flow_concurrency_status" ON "flow_runs" ("tenant_id", "environment_id", "flow_id", "concurrency_value", "run_status");

CREATE INDEX IF NOT EXISTS "idx_flow_runs_tenant_env_created" ON "flow_runs" ("tenant_id", "environment_id", "created_at");

-- migrate:down
DROP TABLE IF EXISTS "flow_runs";
DROP TABLE IF EXISTS "flow_versions";
DROP TABLE IF EXISTS "flows";
