-- migrate:up
-- Payer details (an account number or a name) that name a customer, learned from confirmed bank lines.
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

-- migrate:down
DROP TABLE IF EXISTS "customer_aliases";
