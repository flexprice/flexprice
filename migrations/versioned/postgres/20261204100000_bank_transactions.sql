-- migrate:up
-- Bank statement lines staged until a person confirms them, the payer details that name a customer, and the link
-- from a payment back to the line that wrote it.
CREATE TABLE IF NOT EXISTS "bank_transactions" (
  "id" varchar(50) NOT NULL,
  "tenant_id" varchar(50) NOT NULL,
  "status" varchar(20) NOT NULL DEFAULT 'published',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "created_by" varchar NULL,
  "updated_by" varchar NULL,
  "environment_id" varchar(50) NULL DEFAULT '',
  "fingerprint" varchar(64) NOT NULL,
  "transaction_key" varchar(64) NULL,
  "file_sha256" varchar(64) NULL,
  "file_name" varchar(255) NULL,
  "amount" numeric(20,8) NOT NULL,
  "currency" varchar(10) NOT NULL,
  "value_date" timestamptz NOT NULL,
  "narration" text NULL,
  "payer_name" varchar(255) NULL,
  "payer_account" varchar(100) NULL,
  "reconciliation_status" varchar(20) NOT NULL DEFAULT 'PENDING',
  "ignore_reason" text NULL,
  "duplicate_of_id" varchar(50) NULL,
  "classification" varchar(30) NULL,
  "classification_version" varchar(20) NULL,
  "classified_at" timestamptz NULL,
  "suggested_customer_id" varchar(50) NULL,
  "suggested_split" jsonb NULL,
  "match_evidence" jsonb NULL,
  "customer_id" varchar(50) NULL,
  "split" jsonb NULL,
  "confirmed_by" varchar(50) NULL,
  "confirmed_at" timestamptz NULL,
  CONSTRAINT "bank_transactions_pkey" PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS "idx_bank_transaction_tenant_env_fingerprint" ON "bank_transactions" ("tenant_id", "environment_id", "fingerprint") WHERE (status = 'published');
CREATE INDEX IF NOT EXISTS "idx_bank_transaction_tenant_env_file_sha256" ON "bank_transactions" ("tenant_id", "environment_id", "file_sha256");
CREATE INDEX IF NOT EXISTS "idx_bank_transaction_tenant_env_status_value_date" ON "bank_transactions" ("tenant_id", "environment_id", "reconciliation_status", "value_date");

CREATE TABLE IF NOT EXISTS "customer_aliases" (
  "id" varchar(50) NOT NULL,
  "tenant_id" varchar(50) NOT NULL,
  "status" varchar(20) NOT NULL DEFAULT 'published',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "created_by" varchar NULL,
  "updated_by" varchar NULL,
  "environment_id" varchar(50) NULL DEFAULT '',
  "customer_id" varchar(50) NOT NULL,
  "kind" varchar(20) NOT NULL,
  "value_normalized" varchar(255) NOT NULL,
  "source_type" varchar(20) NULL,
  "source_id" varchar(50) NULL,
  CONSTRAINT "customer_aliases_pkey" PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS "idx_customer_alias_tenant_env_kind_value" ON "customer_aliases" ("tenant_id", "environment_id", "kind", "value_normalized") WHERE ((status)::text = 'published'::text);

SET LOCAL lock_timeout = '5s';
ALTER TABLE "payments" ADD COLUMN IF NOT EXISTS "bank_transaction_id" varchar(50) NULL;

-- migrate:down
SET LOCAL lock_timeout = '5s';
ALTER TABLE "payments" DROP COLUMN IF EXISTS "bank_transaction_id";
DROP TABLE IF EXISTS "customer_aliases";
DROP TABLE IF EXISTS "bank_transactions";
