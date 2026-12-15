-- migrate:up
-- Payer details (a payer name) that name an entity, learned from confirmed bank lines.
CREATE TABLE IF NOT EXISTS "aliases" (
  "id" varchar(50) NOT NULL,
  "tenant_id" varchar(50) NOT NULL,
  "status" varchar(20) NOT NULL DEFAULT 'published',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "created_by" varchar NULL,
  "updated_by" varchar NULL,
  "environment_id" varchar(50) NULL DEFAULT '',
  "entity_id" varchar(50) NOT NULL,
  "entity_type" varchar(20) NOT NULL,
  "value_normalized" varchar(255) NOT NULL,
  "source_type" varchar(20) NOT NULL,
  "source_id" varchar(50) NOT NULL,
  CONSTRAINT "aliases_pkey" PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS "idx_alias_tenant_env_entity_type_value" ON "aliases" ("tenant_id", "environment_id", "entity_type", "value_normalized") WHERE ((status)::text = 'published'::text);

-- migrate:down
DROP TABLE IF EXISTS "aliases";
