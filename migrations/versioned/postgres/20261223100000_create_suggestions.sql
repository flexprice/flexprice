-- migrate:up
--
-- suggestions: suggestions kept for review, such as Ferry's reading of a customer reply on an invoice.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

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


-- migrate:down
--
-- Destructive once replies are read: suggestions and their reviews are dropped.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DROP TABLE IF EXISTS "suggestions";
