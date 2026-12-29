-- migrate:up transaction:false
--
-- A Nylas webhook names its provider thread before the tenant is known, so the thread is found by provider thread id
-- across tenants, and only then is its mailbox checked against the webhook's grant. The tenant-led
-- idx_email_threads_provider_thread cannot serve that lookup; this partial index covers the live rows, with the
-- same predicate the lookup applies so the planner can use it.
--
-- statement_timeout must be 0: a killed CONCURRENTLY build leaves an INVALID index.
-- No IF NOT EXISTS, so a retry fails loudly. To retry, first run:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_email_threads_provider_thread_lookup;

CREATE INDEX CONCURRENTLY idx_email_threads_provider_thread_lookup
  ON email_threads (provider, provider_thread_id)
  WHERE ((status)::text = 'published'::text);


-- migrate:down transaction:false

DROP INDEX CONCURRENTLY IF EXISTS idx_email_threads_provider_thread_lookup;
