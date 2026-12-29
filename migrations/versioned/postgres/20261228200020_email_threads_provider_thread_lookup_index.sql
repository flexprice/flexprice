-- migrate:up
--
-- A Nylas webhook names its provider thread before the tenant is known, so the thread is found by provider thread id
-- across tenants, and only then is its mailbox checked against the webhook's grant. The tenant-led
-- idx_email_threads_provider_thread cannot serve that lookup; this partial index covers the live rows, with the
-- same predicate the lookup applies so the planner can use it.
-- email_threads ships in this release and is still empty, so a plain (non-concurrent) build is instant.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

CREATE INDEX IF NOT EXISTS "idx_email_threads_provider_thread_lookup"
  ON "email_threads" ("provider", "provider_thread_id")
  WHERE ((status)::text = 'published'::text);


-- migrate:down

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DROP INDEX IF EXISTS "idx_email_threads_provider_thread_lookup";
