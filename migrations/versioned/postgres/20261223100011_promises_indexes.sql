-- migrate:up
--
-- promises is new and empty (20261223100010), so plain (non-concurrent) index builds are instant.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

-- An invoice's promises, newest first: the reminder detail, the dispatch guard and settlement.
CREATE INDEX IF NOT EXISTS "idx_promises_invoice_created"
  ON "promises" ("tenant_id", "environment_id", "invoice_id", "created_at" DESC);

-- The grace sweep finds the active promises past their grace, across tenants.
CREATE INDEX IF NOT EXISTS "idx_promises_active_grace"
  ON "promises" ("grace_until")
  WHERE (((state)::text = 'active'::text) AND ((status)::text = 'published'::text));


-- migrate:down

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DROP INDEX IF EXISTS "idx_promises_active_grace";
DROP INDEX IF EXISTS "idx_promises_invoice_created";
