-- migrate:up
-- Bank statement lines staged until a person confirms them (source: how each line reached flexprice).
CREATE TABLE IF NOT EXISTS "bank_transactions" (
  "id" varchar(50) NOT NULL,
  "tenant_id" varchar(50) NOT NULL,
  "status" varchar(20) NOT NULL DEFAULT 'published',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "created_by" varchar NULL,
  "updated_by" varchar NULL,
  "environment_id" varchar(50) NULL DEFAULT '',
  "idempotency_key" varchar(64) NOT NULL,
  "file_sha256" varchar(64) NOT NULL,
  "file_name" varchar(255) NOT NULL,
  "amount" numeric(20,8) NOT NULL,
  "currency" varchar(10) NOT NULL,
  "value_date" timestamptz NOT NULL,
  "narration" text NOT NULL DEFAULT '',
  "payer_name" varchar(255) NOT NULL DEFAULT '',
  "reconciliation_status" varchar(20) NOT NULL DEFAULT 'PENDING',
  "reconciliation_reason" text NOT NULL DEFAULT '',
  "classification" varchar(30) NOT NULL DEFAULT '',
  "classified_at" timestamptz NULL,
  "customer_id" varchar(50) NULL,
  "split" jsonb NULL,
  "confirmed_by" varchar(50) NOT NULL DEFAULT '',
  "confirmed_at" timestamptz NULL,
  "source" varchar(30) NOT NULL DEFAULT 'STATEMENT_UPLOAD',
  CONSTRAINT "bank_transactions_pkey" PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS "idx_bank_transaction_tenant_env_idempotency_key" ON "bank_transactions" ("tenant_id", "environment_id", "idempotency_key") WHERE ((status)::text = 'published'::text);
CREATE INDEX IF NOT EXISTS "idx_bank_transaction_tenant_env_file_sha256" ON "bank_transactions" ("tenant_id", "environment_id", "file_sha256");
CREATE INDEX IF NOT EXISTS "idx_bank_transaction_tenant_env_status_value_date" ON "bank_transactions" ("tenant_id", "environment_id", "reconciliation_status", "value_date");

-- migrate:down
DROP TABLE IF EXISTS "bank_transactions";
