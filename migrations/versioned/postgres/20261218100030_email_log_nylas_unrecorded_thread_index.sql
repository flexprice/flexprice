-- migrate:up transaction:false
-- A customer's reply to a mailbox email whose thread could not be recorded finds that email by this mark. The mark
-- is rare and cleared on recovery, so the index stays tiny however much other mail reaches the mailbox.
--
-- statement_timeout must be 0 on the connection: a build killed by a timeout leaves an INVALID index behind.
-- Deliberately no IF NOT EXISTS, so a retry after a failed build fails loudly; clear it first with
--   DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_nylas_unrecorded_thread;
CREATE INDEX CONCURRENTLY idx_email_log_nylas_unrecorded_thread
  ON email_logs (tenant_id, environment_id)
  WHERE ((metadata ->> 'nylas_unrecorded_thread'::text) IS NOT NULL);

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_nylas_unrecorded_thread;
