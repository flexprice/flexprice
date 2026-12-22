-- migrate:up transaction:false
--
-- When a mailbox email is sent but its thread could not be recorded, the email is marked.
-- A later reply finds that email through this index. The mark is rare and cleared on
-- recovery, so the index stays tiny.
--
-- statement_timeout must be 0: a killed CONCURRENTLY build leaves an INVALID index.
-- No IF NOT EXISTS, so a retry fails loudly. To retry, first run:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_nylas_unrecorded_thread;
-- If the build finished but the version was not recorded, keep the index: when
--   SELECT indisvalid, pg_get_indexdef(indexrelid) FROM pg_index WHERE indexrelid = 'idx_email_log_nylas_unrecorded_thread'::regclass;
-- shows it valid and matching the statement below, record the version instead of dropping it:
--   INSERT INTO schema_migrations (version) VALUES ('20261222100030');

CREATE INDEX CONCURRENTLY idx_email_log_nylas_unrecorded_thread
  ON email_logs (tenant_id, environment_id)
  WHERE ((metadata ->> 'nylas_unrecorded_thread'::text) IS NOT NULL);


-- migrate:down transaction:false

DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_nylas_unrecorded_thread;
