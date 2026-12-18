-- migrate:up
SET lock_timeout = '3s';
SET statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS "workflow_runs" ("id" character varying(50) NOT NULL, "tenant_id" character varying(50) NOT NULL, "status" character varying(20) NOT NULL DEFAULT 'published', "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, "created_by" character varying NULL, "updated_by" character varying NULL, "environment_id" character varying(50) NULL DEFAULT '', "workflow_definition_id" character varying(50) NOT NULL, "workflow_definition_version_id" character varying(50) NOT NULL, "idempotency_key" character varying(255) NOT NULL, "request_hash" character varying(64) NOT NULL, "input" jsonb NULL, "run_status" character varying(20) NOT NULL DEFAULT 'queued', "output" jsonb NULL, "failed_step_id" character varying(50) NULL, "failure_message" text NULL, "temporal_workflow_id" character varying(255) NOT NULL, "temporal_run_id" character varying(255) NULL, "started_at" timestamptz NULL, "completed_at" timestamptz NULL, PRIMARY KEY ("id"));

CREATE UNIQUE INDEX IF NOT EXISTS "idx_workflow_runs_definition_idempotency_key_unique" ON "workflow_runs" ("tenant_id", "environment_id", "workflow_definition_id", "idempotency_key");

CREATE INDEX IF NOT EXISTS "idx_workflow_runs_tenant_env_definition_created" ON "workflow_runs" ("tenant_id", "environment_id", "workflow_definition_id", "created_at");

CREATE INDEX IF NOT EXISTS "idx_workflow_runs_tenant_env_created" ON "workflow_runs" ("tenant_id", "environment_id", "created_at");

-- migrate:down
DROP TABLE IF EXISTS "workflow_runs";
