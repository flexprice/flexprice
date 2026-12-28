-- migrate:up
--
-- promises: a customer's promises to pay an invoice, one row per tranche.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS "promises" (
  "id" varchar(50) NOT NULL,
  "tenant_id" varchar(50) NOT NULL,
  "status" varchar(20) NOT NULL DEFAULT 'published',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "created_by" varchar NULL,
  "updated_by" varchar NULL,
  "environment_id" varchar(50) NULL DEFAULT '',
  "invoice_id" varchar(50) NOT NULL,
  "customer_id" varchar(50) NOT NULL,
  "source_email_log_id" varchar(50) NULL,
  "tranche_group_id" varchar(50) NULL,
  "tranche_index" bigint NOT NULL DEFAULT 1,
  "promised_amount" numeric(20,8) NOT NULL,
  "currency" varchar(10) NOT NULL,
  "promised_date" date NULL,
  "grace_days" bigint NOT NULL DEFAULT 0,
  "grace_until" timestamptz NULL,
  "state" varchar(20) NOT NULL,
  "note" text NULL,
  "resolved_at" timestamptz NULL,
  "resolved_reason" varchar(30) NULL,
  PRIMARY KEY ("id")
);


-- migrate:down
--
-- Destructive once promises are recorded: they are dropped, and reminders they held stay held.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DROP TABLE IF EXISTS "promises";
