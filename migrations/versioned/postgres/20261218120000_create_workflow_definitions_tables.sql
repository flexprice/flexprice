-- migrate:up
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS "workflow_definitions" ("id" character varying(50) NOT NULL, "tenant_id" character varying(50) NOT NULL, "status" character varying(20) NOT NULL DEFAULT 'published', "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, "created_by" character varying NULL, "updated_by" character varying NULL, "environment_id" character varying(50) NULL DEFAULT '', "lookup_key" character varying(255) NOT NULL, "name" character varying(255) NOT NULL, "current_version_id" character varying(50) NOT NULL, PRIMARY KEY ("id"));

CREATE TABLE IF NOT EXISTS "workflow_definition_versions" ("id" character varying(50) NOT NULL, "tenant_id" character varying(50) NOT NULL, "status" character varying(20) NOT NULL DEFAULT 'published', "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, "created_by" character varying NULL, "updated_by" character varying NULL, "environment_id" character varying(50) NULL DEFAULT '', "workflow_definition_id" character varying(50) NOT NULL, "version" bigint NOT NULL, "schema_version" bigint NOT NULL, "trigger_type" character varying(50) NOT NULL, "definition" jsonb NOT NULL, PRIMARY KEY ("id"));

CREATE UNIQUE INDEX IF NOT EXISTS "idx_workflow_definitions_tenant_env_lookup_key_published" ON "workflow_definitions" ("tenant_id", "environment_id", "lookup_key") WHERE (((status)::text = 'published'::text) AND (lookup_key IS NOT NULL) AND ((lookup_key)::text <> ''::text));

CREATE INDEX IF NOT EXISTS "idx_workflow_definitions_tenant_env_status_created" ON "workflow_definitions" ("tenant_id", "environment_id", "status", "created_at");

CREATE UNIQUE INDEX IF NOT EXISTS "idx_workflow_definition_versions_definition_version_unique" ON "workflow_definition_versions" ("tenant_id", "environment_id", "workflow_definition_id", "version");

-- migrate:down
DROP TABLE IF EXISTS "workflow_definition_versions";
DROP TABLE IF EXISTS "workflow_definitions";
