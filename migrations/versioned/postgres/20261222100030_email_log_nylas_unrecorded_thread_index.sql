-- migrate:up transaction:false
-- A reply to a mailbox email whose thread could not be recorded finds that email by this mark; the mark is rare and
-- cleared on recovery, so the index stays tiny. statement_timeout must be 0: a killed build leaves an INVALID index.
-- No IF NOT EXISTS, so a retry fails loudly: DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_nylas_unrecorded_thread.
CREATE INDEX CONCURRENTLY idx_email_log_nylas_unrecorded_thread
  ON email_logs (tenant_id, environment_id)
  WHERE ((metadata ->> 'nylas_unrecorded_thread'::text) IS NOT NULL);

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_nylas_unrecorded_thread;
