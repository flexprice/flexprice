-- migrate:up
CREATE TABLE IF NOT EXISTS "collection_cases" (
  "id" varchar(50) NOT NULL,
  "tenant_id" varchar(50) NOT NULL,
  "status" varchar(20) NOT NULL DEFAULT 'published',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "created_by" varchar NULL,
  "updated_by" varchar NULL,
  "environment_id" varchar(50) NULL DEFAULT '',
  "invoice_id" varchar(50) NOT NULL,
  "case_status" varchar(30) NOT NULL DEFAULT 'active',
  "pause_reason" varchar(50) NULL,
  "paused_until" timestamptz NULL,
  "last_message_at" timestamptz NULL,
  CONSTRAINT "collection_cases_pkey" PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS "idx_collection_cases_invoice" ON "collection_cases" ("tenant_id", "environment_id", "invoice_id") WHERE ((status)::text = 'published'::text);

-- migrate:down
DROP TABLE IF EXISTS "collection_cases";
