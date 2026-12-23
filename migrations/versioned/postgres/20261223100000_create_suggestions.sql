-- migrate:up
CREATE TABLE IF NOT EXISTS "suggestions" (
  "id" varchar(50) NOT NULL,
  "tenant_id" varchar(50) NOT NULL,
  "status" varchar(20) NOT NULL DEFAULT 'published',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "created_by" varchar NULL,
  "updated_by" varchar NULL,
  "environment_id" varchar(50) NULL DEFAULT '',
  "entity_type" varchar(50) NOT NULL,
  "entity_id" varchar(50) NOT NULL,
  "source_email_log_id" varchar(50) NULL,
  "suggestion_type" varchar(50) NOT NULL,
  "source" varchar(20) NOT NULL,
  "confidence" bigint NOT NULL DEFAULT 0,
  "evidence" jsonb NULL,
  "payload" jsonb NOT NULL,
  "review_status" varchar(20) NOT NULL DEFAULT 'pending',
  "override_payload" jsonb NULL,
  "reviewed_by" varchar(50) NULL,
  "reviewed_at" timestamptz NULL,
  PRIMARY KEY ("id")
);
-- The table is new, so plain builds inside this transaction block nothing.
-- Each message is read once per suggestion type: a redelivered webhook or a retried workflow adds no second row.
CREATE UNIQUE INDEX IF NOT EXISTS "idx_suggestions_source_message" ON "suggestions" ("tenant_id", "environment_id", "source_email_log_id", "suggestion_type") WHERE ((source_email_log_id IS NOT NULL) AND ((status)::text = 'published'::text));
CREATE INDEX IF NOT EXISTS "idx_suggestions_entity_review" ON "suggestions" ("tenant_id", "environment_id", "entity_type", "entity_id", "review_status");

-- migrate:down
DROP TABLE IF EXISTS "suggestions";
