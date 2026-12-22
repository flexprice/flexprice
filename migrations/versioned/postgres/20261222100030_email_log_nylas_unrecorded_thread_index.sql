-- migrate:up transaction:false
--
-- When a mailbox email is sent but its thread could not be recorded, the email is marked.
-- A later reply finds that email through this index. The mark is rare and cleared on
-- recovery, so the index stays tiny.
--
-- statement_timeout must be 0: a killed CONCURRENTLY build leaves an INVALID index.
-- No IF NOT EXISTS, so a retry fails loudly. To retry, first run:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_nylas_unrecorded_thread;

CREATE INDEX CONCURRENTLY idx_email_log_nylas_unrecorded_thread
  ON email_logs (tenant_id, environment_id)
  WHERE ((metadata ->> 'nylas_unrecorded_thread'::text) IS NOT NULL);


-- migrate:down transaction:false

DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_nylas_unrecorded_thread;
